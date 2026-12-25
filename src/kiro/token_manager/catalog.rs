// Copyright (c) 2026 Harllan He. Licensed under MIT.
//! 账号模型目录：各账号 `ListAvailableModels` 结果的并集，以及每个模型被哪些账号支持。
//!
//! 单个账号的结果会随订阅、区域、企业策略而不同。目录对所有已启用账号取并集，
//! 不让某一个账号的结果决定整张表；账号刷新失败时沿用它上次成功的结果。
//! 已禁用账号不参与并集，它独有的模型随之从目录中消失。

use std::collections::HashMap;
use std::time::{Duration, Instant};

use parking_lot::Mutex;

use crate::kiro::model::available_models::AvailableModelInfo;

/// 同一账号两次拉取之间的最短间隔（无论上次成功与否），避免上游异常时反复重试
pub(crate) const MODEL_CATALOG_RETRY_INTERVAL: Duration = Duration::from_secs(2 * 60);

/// 目录的刷新方式
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum CatalogRefresh {
    /// 只拉取过期或从未拉取过的账号
    IfStale,
    /// 重新拉取所有已启用账号
    Force,
}

/// 参与目录的账号（已启用）
pub(crate) struct EnabledAccount {
    pub(crate) id: u64,
    pub(crate) email: Option<String>,
}

/// 目录中的账号及其模型列表是否已知
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct CatalogAccount {
    pub id: u64,
    pub email: Option<String>,
    /// 该账号至少成功拉取过一次模型列表；`false` 表示支持情况未知，不能当作「不支持」
    pub known: bool,
}

/// 目录中的模型及支持它的账号
#[derive(Debug, Clone)]
pub struct CatalogModel {
    pub info: AvailableModelInfo,
    /// 支持该模型的账号 ID（只含 `known` 的账号）
    pub supported_by: Vec<u64>,
}

/// 某一时刻的目录：已启用账号和它们的模型并集
#[derive(Debug, Clone, Default)]
pub struct ModelCatalogSnapshot {
    /// 按账号 ID 升序
    pub accounts: Vec<CatalogAccount>,
    /// 按「账号 ID 升序、账号内上游顺序」首次出现的顺序，顺序在刷新之间保持稳定
    pub models: Vec<CatalogModel>,
}

struct SuccessfulFetch {
    models: Vec<AvailableModelInfo>,
    fetched_at: Instant,
}

struct AccountModels {
    /// 上次成功拉取的结果；从未成功过为 `None`
    last_success: Option<SuccessfulFetch>,
    /// 最近一次发起拉取的时间（无论成败）
    attempted_at: Instant,
}

impl AccountModels {
    fn needs_refresh(&self, ttl: Duration, now: Instant) -> bool {
        let attempted_recently =
            now.saturating_duration_since(self.attempted_at) < MODEL_CATALOG_RETRY_INTERVAL;
        if attempted_recently {
            return false;
        }
        self.last_success
            .as_ref()
            .is_none_or(|fetch| now.saturating_duration_since(fetch.fetched_at) >= ttl)
    }
}

/// 各账号最近一次成功拉取的模型列表
#[derive(Default)]
pub(crate) struct ModelCatalog {
    accounts: Mutex<HashMap<u64, AccountModels>>,
}

impl ModelCatalog {
    /// `ids` 中需要拉取的账号：从未成功过或结果超过 `ttl`，且最近没有尝试过
    pub(crate) fn stale_among(&self, ids: &[u64], ttl: Duration, now: Instant) -> Vec<u64> {
        let accounts = self.accounts.lock();
        ids.iter()
            .copied()
            .filter(|id| {
                accounts
                    .get(id)
                    .is_none_or(|account| account.needs_refresh(ttl, now))
            })
            .collect()
    }

    /// 记录已对这些账号发起拉取，期间其他请求不会重复拉取
    pub(crate) fn mark_attempted(&self, ids: &[u64]) {
        let now = Instant::now();
        let mut accounts = self.accounts.lock();
        for id in ids {
            accounts
                .entry(*id)
                .and_modify(|account| account.attempted_at = now)
                .or_insert(AccountModels {
                    last_success: None,
                    attempted_at: now,
                });
        }
    }

    pub(crate) fn record_success(&self, id: u64, models: Vec<AvailableModelInfo>) {
        let now = Instant::now();
        self.accounts.lock().insert(
            id,
            AccountModels {
                last_success: Some(SuccessfulFetch {
                    models,
                    fetched_at: now,
                }),
                attempted_at: now,
            },
        );
    }

    /// 丢弃某账号的结果（账号被修改或删除后，旧结果不再可信）
    pub(crate) fn invalidate(&self, id: u64) {
        self.accounts.lock().remove(&id);
    }

    /// 已启用账号的模型并集
    pub(crate) fn snapshot(&self, enabled: &[EnabledAccount]) -> ModelCatalogSnapshot {
        let accounts = self.accounts.lock();
        let mut enabled: Vec<&EnabledAccount> = enabled.iter().collect();
        enabled.sort_by_key(|account| account.id);

        let mut snapshot = ModelCatalogSnapshot::default();
        let mut index_by_model_id: HashMap<String, usize> = HashMap::new();
        for account in enabled {
            let fetch = accounts
                .get(&account.id)
                .and_then(|entry| entry.last_success.as_ref());
            snapshot.accounts.push(CatalogAccount {
                id: account.id,
                email: account.email.clone(),
                known: fetch.is_some(),
            });

            for info in fetch.into_iter().flat_map(|fetch| &fetch.models) {
                let Some(&index) = index_by_model_id.get(&info.model_id) else {
                    index_by_model_id.insert(info.model_id.clone(), snapshot.models.len());
                    snapshot.models.push(CatalogModel {
                        info: info.clone(),
                        supported_by: vec![account.id],
                    });
                    continue;
                };
                let supported_by = &mut snapshot.models[index].supported_by;
                if supported_by.last() != Some(&account.id) {
                    supported_by.push(account.id);
                }
            }
        }
        snapshot
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    const TTL: Duration = Duration::from_secs(3600);

    fn info(model_id: &str) -> AvailableModelInfo {
        AvailableModelInfo {
            model_id: model_id.to_string(),
            model_name: String::new(),
            description: None,
            rate_multiplier: None,
            token_limits: Default::default(),
            additional_model_request_fields_schema: None,
        }
    }

    fn infos(ids: &[&str]) -> Vec<AvailableModelInfo> {
        ids.iter().map(|id| info(id)).collect()
    }

    fn enabled(ids: &[u64]) -> Vec<EnabledAccount> {
        ids.iter()
            .map(|&id| EnabledAccount {
                id,
                email: Some(format!("a{id}@example.com")),
            })
            .collect()
    }

    fn model_ids(snapshot: &ModelCatalogSnapshot) -> Vec<&str> {
        snapshot
            .models
            .iter()
            .map(|m| m.info.model_id.as_str())
            .collect()
    }

    #[test]
    fn snapshot_is_union_of_enabled_accounts_with_supporters() {
        let catalog = ModelCatalog::default();
        catalog.record_success(1, infos(&["claude-sonnet-5.5", "claude-opus-5.5"]));
        catalog.record_success(2, infos(&["claude-sonnet-5.5", "gpt-5.6-sol"]));

        let snapshot = catalog.snapshot(&enabled(&[1, 2]));

        assert_eq!(
            model_ids(&snapshot),
            ["claude-sonnet-5.5", "claude-opus-5.5", "gpt-5.6-sol"]
        );
        assert_eq!(snapshot.models[0].supported_by, [1, 2]);
        assert_eq!(snapshot.models[1].supported_by, [1]);
        assert_eq!(snapshot.models[2].supported_by, [2]);
    }

    #[test]
    fn snapshot_order_does_not_depend_on_input_order() {
        let catalog = ModelCatalog::default();
        catalog.record_success(1, infos(&["a", "b"]));
        catalog.record_success(2, infos(&["c"]));

        let forward = catalog.snapshot(&enabled(&[1, 2]));
        let backward = catalog.snapshot(&enabled(&[2, 1]));

        assert_eq!(model_ids(&forward), ["a", "b", "c"]);
        assert_eq!(model_ids(&backward), ["a", "b", "c"]);
        assert_eq!(forward.accounts, backward.accounts);
    }

    #[test]
    fn disabled_account_models_disappear_from_union() {
        let catalog = ModelCatalog::default();
        catalog.record_success(1, infos(&["shared", "only-1"]));
        catalog.record_success(2, infos(&["shared", "only-2"]));

        let snapshot = catalog.snapshot(&enabled(&[1]));

        assert_eq!(model_ids(&snapshot), ["shared", "only-1"]);
        assert_eq!(snapshot.models[0].supported_by, [1]);
        assert_eq!(snapshot.accounts.len(), 1);
    }

    #[test]
    fn account_never_fetched_is_unknown_not_unsupported() {
        let catalog = ModelCatalog::default();
        catalog.record_success(1, infos(&["a"]));

        let snapshot = catalog.snapshot(&enabled(&[1, 2]));

        let known: Vec<(u64, bool)> = snapshot.accounts.iter().map(|a| (a.id, a.known)).collect();
        assert_eq!(known, [(1, true), (2, false)]);
        assert_eq!(snapshot.models[0].supported_by, [1]);
    }

    #[test]
    fn failed_attempt_keeps_previous_result() {
        let catalog = ModelCatalog::default();
        catalog.record_success(1, infos(&["a"]));

        catalog.mark_attempted(&[1]);
        let snapshot = catalog.snapshot(&enabled(&[1]));

        assert_eq!(model_ids(&snapshot), ["a"]);
        assert!(snapshot.accounts[0].known);
    }

    #[test]
    fn duplicate_model_in_one_account_is_counted_once() {
        let catalog = ModelCatalog::default();
        catalog.record_success(1, infos(&["a", "a"]));

        let snapshot = catalog.snapshot(&enabled(&[1]));

        assert_eq!(snapshot.models.len(), 1);
        assert_eq!(snapshot.models[0].supported_by, [1]);
    }

    #[test]
    fn invalidate_makes_account_unknown_again() {
        let catalog = ModelCatalog::default();
        catalog.record_success(1, infos(&["a"]));

        catalog.invalidate(1);

        let snapshot = catalog.snapshot(&enabled(&[1]));
        assert!(snapshot.models.is_empty());
        assert!(!snapshot.accounts[0].known);
    }

    #[test]
    fn stale_among_selects_missing_and_expired_accounts() {
        let catalog = ModelCatalog::default();
        let now = Instant::now();
        catalog.record_success(1, infos(&["a"]));

        // 刚成功拉取：新鲜；从未见过的账号：需要拉取
        assert_eq!(catalog.stale_among(&[1, 2], TTL, now), [2]);

        // 超过 ttl：需要拉取
        let later = now + TTL + Duration::from_secs(1);
        assert_eq!(catalog.stale_among(&[1, 2], TTL, later), [1, 2]);
    }

    #[test]
    fn recent_attempt_suppresses_refetch_until_retry_interval() {
        let catalog = ModelCatalog::default();
        let now = Instant::now();
        catalog.mark_attempted(&[1]);

        assert!(catalog.stale_among(&[1], TTL, now).is_empty());

        let after_retry = now + MODEL_CATALOG_RETRY_INTERVAL + Duration::from_secs(1);
        assert_eq!(catalog.stale_among(&[1], TTL, after_retry), [1]);
    }

    #[test]
    fn failed_attempt_of_expired_account_is_not_retried_immediately() {
        let catalog = ModelCatalog::default();
        catalog.record_success(1, infos(&["a"]));
        // ttl 为 0：上次成功的结果已视为过期
        assert_eq!(
            catalog.stale_among(
                &[1],
                Duration::ZERO,
                Instant::now() + MODEL_CATALOG_RETRY_INTERVAL
            ),
            [1]
        );

        catalog.mark_attempted(&[1]);

        // 刚尝试过（即使失败）就不再重复拉取，上次成功的结果继续使用
        assert!(
            catalog
                .stale_among(&[1], Duration::ZERO, Instant::now())
                .is_empty()
        );
        let snapshot = catalog.snapshot(&enabled(&[1]));
        assert_eq!(model_ids(&snapshot), ["a"]);
    }
}
