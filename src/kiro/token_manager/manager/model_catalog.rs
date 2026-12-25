//! 账号模型目录的刷新：对已启用账号并发拉取 `ListAvailableModels`，结果写入 `ModelCatalog`。
//!
//! # 刷新不会因请求取消而中断
//! 拉取会刷新 Token，取消它可能丢失刚轮换的 refreshToken。因此刷新在独立任务里执行，
//! 调用方最多等待 `MODEL_CATALOG_MAX_WAIT`，超时只是不再等待，刷新继续在后台完成，
//! 已完成账号的结果随时可见。
//!
//! # 失败处理
//! 某账号拉取失败或返回空列表时记录日志，并沿用它上次成功的结果；
//! 从未成功过的账号在目录中标为「未知」，不会被当作「不支持」。
use super::super::catalog::{CatalogRefresh, EnabledAccount, ModelCatalogSnapshot};
use super::super::types::MultiTokenManager;
use crate::kiro::model::available_models::AvailableModelsResponse;
use crate::model::live_models::{self, LiveModels};
use std::future::Future;
use std::sync::Arc;
use std::time::{Duration, Instant};

/// 调用方为等待目录刷新最多阻塞的时长
pub(crate) const MODEL_CATALOG_MAX_WAIT: Duration = Duration::from_secs(15);

/// 后台任务检查目录是否过期的间隔；只有过期的账号才会真正发起拉取
const MODEL_CATALOG_SYNC_INTERVAL: Duration = Duration::from_secs(5 * 60);

/// 发布目录里的模型 ID。目录为空时保留上一次发布的结果：
/// 暂时没有可用账号不应让模型名解析丢掉已知的上游模型
fn publish_live_models(snapshot: &ModelCatalogSnapshot) {
    if snapshot.models.is_empty() {
        return;
    }
    let ids = snapshot
        .models
        .iter()
        .map(|model| model.info.model_id.clone())
        .collect();
    live_models::publish(LiveModels::new(ids));
}

impl MultiTokenManager {
    /// 已启用账号的模型并集（含每个模型被哪些账号支持）
    ///
    /// 先按 `refresh` 刷新需要刷新的账号，再返回当前目录，并把模型 ID 发布给模型名解析。
    /// 没有任何账号拉取成功过时，`models` 为空。
    pub async fn model_catalog(self: &Arc<Self>, refresh: CatalogRefresh) -> ModelCatalogSnapshot {
        let snapshot = self
            .model_catalog_with(refresh, MODEL_CATALOG_MAX_WAIT, |manager, id| async move {
                manager.list_available_models_for(id).await
            })
            .await;
        publish_live_models(&snapshot);
        snapshot
    }

    /// 启动后台任务，定期刷新模型目录并发布给模型名解析（启动后立即刷新一次）
    pub fn spawn_model_catalog_sync(self: &Arc<Self>) {
        let manager = Arc::clone(self);
        tokio::spawn(async move {
            loop {
                manager.model_catalog(CatalogRefresh::IfStale).await;
                tokio::time::sleep(MODEL_CATALOG_SYNC_INTERVAL).await;
            }
        });
    }

    /// `model_catalog` 的可注入实现（拉取动作与最长等待时间可替换，便于测试）
    pub(crate) async fn model_catalog_with<P, Fut>(
        self: &Arc<Self>,
        refresh: CatalogRefresh,
        max_wait: Duration,
        fetch: P,
    ) -> ModelCatalogSnapshot
    where
        P: Fn(Arc<Self>, u64) -> Fut + Send + Sync + 'static,
        Fut: Future<Output = anyhow::Result<AvailableModelsResponse>> + Send + 'static,
    {
        // 锁外快速路径：稳态下没有需要刷新的账号，不起任务
        if !self.model_catalog_targets(refresh).is_empty() {
            let this = Arc::clone(self);
            let task =
                tokio::spawn(async move { this.refresh_model_catalog(refresh, fetch).await });
            match tokio::time::timeout(max_wait, task).await {
                Ok(Ok(())) => {}
                Ok(Err(e)) => tracing::error!("模型目录刷新任务异常退出: {}", e),
                Err(_) => tracing::debug!(
                    "模型目录刷新超过 {:?} 仍未完成，先返回已有结果，刷新在后台继续",
                    max_wait
                ),
            }
        }
        self.model_catalog.snapshot(&self.enabled_accounts())
    }

    async fn refresh_model_catalog<P, Fut>(self: &Arc<Self>, refresh: CatalogRefresh, fetch: P)
    where
        P: Fn(Arc<Self>, u64) -> Fut,
        Fut: Future<Output = anyhow::Result<AvailableModelsResponse>>,
    {
        // 串行化：并发请求同时发现过期时，只有第一个真正拉取，其余在这里排队
        let _guard = self.model_catalog_refresh_lock.lock().await;
        // 锁内重新计算：排队期间前一个任务可能已经刷新了这批账号
        let targets = self.model_catalog_targets(refresh);
        if targets.is_empty() {
            return;
        }
        self.model_catalog.mark_attempted(&targets);

        let fetch = &fetch;
        futures::future::join_all(targets.into_iter().map(|id| async move {
            let result = fetch(Arc::clone(self), id).await;
            self.record_model_catalog_fetch(id, result);
        }))
        .await;
    }

    fn record_model_catalog_fetch(&self, id: u64, result: anyhow::Result<AvailableModelsResponse>) {
        match result {
            Ok(resp) if !resp.models.is_empty() => {
                self.model_catalog.record_success(id, resp.models)
            }
            Ok(_) => tracing::warn!(
                "账号 #{} 的 ListAvailableModels 返回空列表，沿用上次结果",
                id
            ),
            Err(e) => tracing::warn!("账号 #{} 拉取模型列表失败，沿用上次结果: {}", id, e),
        }
    }

    /// 需要拉取的已启用账号
    fn model_catalog_targets(&self, refresh: CatalogRefresh) -> Vec<u64> {
        let enabled_ids: Vec<u64> = self
            .enabled_accounts()
            .into_iter()
            .map(|account| account.id)
            .collect();
        match refresh {
            CatalogRefresh::Force => enabled_ids,
            CatalogRefresh::IfStale => {
                let ttl = Duration::from_secs(self.config.model_cache_ttl_secs);
                self.model_catalog
                    .stale_among(&enabled_ids, ttl, Instant::now())
            }
        }
    }

    fn enabled_accounts(&self) -> Vec<EnabledAccount> {
        self.entries
            .lock()
            .iter()
            .filter(|entry| !entry.disabled)
            .map(|entry| EnabledAccount {
                id: entry.id,
                email: entry.credentials.email.clone(),
            })
            .collect()
    }
}
