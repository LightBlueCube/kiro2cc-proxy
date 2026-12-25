// Copyright (c) 2026 Harllan He. Licensed under MIT.
// 账号模型目录：并集、失败沿用、禁用排除、单次飞行与超时部分结果
#[cfg(test)]
mod tests {
    use super::super::super::catalog::{CatalogRefresh, ModelCatalogSnapshot};
    use super::super::super::types::MultiTokenManager;
    use super::super::affinity::tests::make_valid_cred;
    use crate::kiro::model::available_models::{
        AvailableModelInfo, AvailableModelsResponse, TokenLimits,
    };
    use crate::model::config::Config;
    use std::sync::Arc;
    use std::sync::atomic::{AtomicUsize, Ordering};
    use std::time::Duration;

    const WAIT: Duration = Duration::from_secs(5);

    fn manager_with_two() -> Arc<MultiTokenManager> {
        let a = make_valid_cred("t1");
        let b = make_valid_cred("t2");
        Arc::new(MultiTokenManager::new(Config::default(), vec![a, b], None, None, false).unwrap())
    }

    fn resp(ids: &[&str]) -> AvailableModelsResponse {
        AvailableModelsResponse {
            models: ids
                .iter()
                .map(|id| AvailableModelInfo {
                    model_id: id.to_string(),
                    model_name: String::new(),
                    description: None,
                    rate_multiplier: None,
                    token_limits: TokenLimits::default(),
                    additional_model_request_fields_schema: None,
                })
                .collect(),
        }
    }

    fn model_ids(snapshot: &ModelCatalogSnapshot) -> Vec<&str> {
        snapshot
            .models
            .iter()
            .map(|m| m.info.model_id.as_str())
            .collect()
    }

    fn known_flags(snapshot: &ModelCatalogSnapshot) -> Vec<(u64, bool)> {
        snapshot.accounts.iter().map(|a| (a.id, a.known)).collect()
    }

    /// #1 有 sonnet 与 opus，#2 有 sonnet 与 gpt
    async fn fetch_per_account(
        _: Arc<MultiTokenManager>,
        id: u64,
    ) -> anyhow::Result<AvailableModelsResponse> {
        match id {
            1 => Ok(resp(&["claude-sonnet-5.5", "claude-opus-5.5"])),
            _ => Ok(resp(&["claude-sonnet-5.5", "gpt-5.6-sol"])),
        }
    }

    #[tokio::test]
    async fn catalog_is_union_of_enabled_accounts() {
        let m = manager_with_two();

        let snapshot = m
            .model_catalog_with(CatalogRefresh::IfStale, WAIT, fetch_per_account)
            .await;

        assert_eq!(
            model_ids(&snapshot),
            ["claude-sonnet-5.5", "claude-opus-5.5", "gpt-5.6-sol"]
        );
        assert_eq!(snapshot.models[0].supported_by, [1, 2]);
        assert_eq!(snapshot.models[1].supported_by, [1]);
        assert_eq!(snapshot.models[2].supported_by, [2]);
        assert_eq!(known_flags(&snapshot), [(1, true), (2, true)]);
    }

    #[tokio::test]
    async fn failed_account_is_unknown_then_keeps_last_success() {
        let m = manager_with_two();

        // #2 从未成功：未知，不影响 #1 的模型
        let first = m
            .model_catalog_with(CatalogRefresh::IfStale, WAIT, |_, id| async move {
                if id == 1 {
                    Ok(resp(&["a"]))
                } else {
                    Err(anyhow::anyhow!("boom"))
                }
            })
            .await;
        assert_eq!(model_ids(&first), ["a"]);
        assert_eq!(known_flags(&first), [(1, true), (2, false)]);

        // #2 成功后进入并集
        let second = m
            .model_catalog_with(CatalogRefresh::Force, WAIT, |_, id| async move {
                Ok(resp(if id == 1 { &["a"] } else { &["a", "b"] }))
            })
            .await;
        assert_eq!(model_ids(&second), ["a", "b"]);

        // 之后 #2 又失败：沿用它上次成功的结果，模型不会消失
        let third = m
            .model_catalog_with(CatalogRefresh::Force, WAIT, |_, id| async move {
                if id == 1 {
                    Ok(resp(&["a"]))
                } else {
                    Err(anyhow::anyhow!("boom"))
                }
            })
            .await;
        assert_eq!(model_ids(&third), ["a", "b"]);
        assert_eq!(known_flags(&third), [(1, true), (2, true)]);
    }

    #[tokio::test]
    async fn empty_list_is_treated_as_failure() {
        let m = manager_with_two();
        m.model_catalog_with(CatalogRefresh::IfStale, WAIT, fetch_per_account)
            .await;

        let snapshot = m
            .model_catalog_with(CatalogRefresh::Force, WAIT, |_, _| async { Ok(resp(&[])) })
            .await;

        assert_eq!(snapshot.models.len(), 3);
    }

    #[tokio::test]
    async fn disabled_account_models_leave_the_catalog() {
        let m = manager_with_two();
        m.model_catalog_with(CatalogRefresh::IfStale, WAIT, fetch_per_account)
            .await;

        m.set_disabled(1, true).await.unwrap();
        let snapshot = m
            .model_catalog_with(CatalogRefresh::IfStale, WAIT, fetch_per_account)
            .await;

        assert_eq!(model_ids(&snapshot), ["claude-sonnet-5.5", "gpt-5.6-sol"]);
        assert_eq!(snapshot.models[0].supported_by, [2]);
        assert_eq!(known_flags(&snapshot), [(2, true)]);
    }

    #[tokio::test]
    async fn if_stale_does_not_refetch_fresh_accounts_but_force_does() {
        let m = manager_with_two();
        let calls = Arc::new(AtomicUsize::new(0));
        let fetch = {
            let calls = calls.clone();
            move |_: Arc<MultiTokenManager>, _: u64| {
                calls.fetch_add(1, Ordering::SeqCst);
                async { Ok(resp(&["a"])) }
            }
        };

        m.model_catalog_with(CatalogRefresh::IfStale, WAIT, fetch.clone())
            .await;
        assert_eq!(calls.load(Ordering::SeqCst), 2);

        m.model_catalog_with(CatalogRefresh::IfStale, WAIT, fetch.clone())
            .await;
        assert_eq!(calls.load(Ordering::SeqCst), 2);

        m.model_catalog_with(CatalogRefresh::Force, WAIT, fetch)
            .await;
        assert_eq!(calls.load(Ordering::SeqCst), 4);
    }

    #[tokio::test]
    async fn concurrent_callers_fetch_each_account_once() {
        let m = manager_with_two();
        let calls = Arc::new(AtomicUsize::new(0));
        let fetch = {
            let calls = calls.clone();
            move |_: Arc<MultiTokenManager>, _: u64| {
                calls.fetch_add(1, Ordering::SeqCst);
                async {
                    tokio::time::sleep(Duration::from_millis(30)).await;
                    Ok(resp(&["a"]))
                }
            }
        };

        let (a, b, c) = tokio::join!(
            m.model_catalog_with(CatalogRefresh::IfStale, WAIT, fetch.clone()),
            m.model_catalog_with(CatalogRefresh::IfStale, WAIT, fetch.clone()),
            m.model_catalog_with(CatalogRefresh::IfStale, WAIT, fetch),
        );

        assert_eq!(calls.load(Ordering::SeqCst), 2);
        for snapshot in [a, b, c] {
            assert_eq!(model_ids(&snapshot), ["a"]);
        }
    }

    #[tokio::test]
    async fn slow_account_returns_partial_result_and_finishes_in_background() {
        let m = manager_with_two();

        let partial = m
            .model_catalog_with(
                CatalogRefresh::IfStale,
                Duration::from_millis(30),
                |_, id| async move {
                    if id == 2 {
                        tokio::time::sleep(Duration::from_millis(200)).await;
                    }
                    Ok(resp(&["a"]))
                },
            )
            .await;
        assert_eq!(known_flags(&partial), [(1, true), (2, false)]);

        tokio::time::sleep(Duration::from_millis(300)).await;
        let done = m
            .model_catalog_with(CatalogRefresh::IfStale, WAIT, fetch_per_account)
            .await;
        assert_eq!(known_flags(&done), [(1, true), (2, true)]);
    }

    #[tokio::test]
    async fn invalidating_an_account_makes_it_unknown_until_refetched() {
        let m = manager_with_two();
        m.model_catalog_with(CatalogRefresh::IfStale, WAIT, fetch_per_account)
            .await;

        m.invalidate_model_support(2);
        let snapshot = m
            .model_catalog_with(CatalogRefresh::IfStale, WAIT, |_, _| async {
                Err(anyhow::anyhow!("boom"))
            })
            .await;

        assert_eq!(known_flags(&snapshot), [(1, true), (2, false)]);
        assert_eq!(
            model_ids(&snapshot),
            ["claude-sonnet-5.5", "claude-opus-5.5"]
        );
    }
}
