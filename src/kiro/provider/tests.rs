//! provider 测试（原内联测试整体迁移）
#![cfg(test)]

#[cfg(test)]
mod tests {

    use std::sync::Arc;

    use crate::kiro::endpoint::{BUCKET_THROTTLE_DURATION, Endpoint, EndpointName, UpstreamApi};
    use crate::kiro::model::credentials::{
        BUILDER_ID_PLACEHOLDER_PROFILE_ARN, KiroCredentials, SOCIAL_PROFILE_ARN,
    };
    use crate::kiro::provider::{KiroProvider, UpstreamRoute};
    use crate::kiro::token_manager::{CallContext, MultiTokenManager};
    use crate::model::config::Config;
    use reqwest::header::{AUTHORIZATION, CONTENT_TYPE};

    fn create_test_provider(config: Config, credentials: KiroCredentials) -> KiroProvider {
        let tm = MultiTokenManager::new(config, vec![credentials], None, None, false).unwrap();
        KiroProvider::new(Arc::new(tm))
    }

    #[test]
    fn test_base_url() {
        let config = Config::default();
        let credentials = KiroCredentials::default();
        let provider = create_test_provider(config, credentials);
        assert!(provider.base_url().contains("amazonaws.com"));
        assert!(provider.base_url().contains("generateAssistantResponse"));
    }

    #[test]
    fn test_base_domain() {
        let mut config = Config::default();
        config.region = "us-east-1".to_string();
        let credentials = KiroCredentials::default();
        let provider = create_test_provider(config, credentials);
        assert_eq!(provider.base_domain(), "q.us-east-1.amazonaws.com");
    }

    #[test]
    fn test_build_headers() {
        let mut config = Config::default();
        config.region = "us-east-1".to_string();
        config.kiro_version = "0.8.0".to_string();

        let mut credentials = KiroCredentials::default();
        credentials.profile_arn = Some("arn:aws:sso::123456789:profile/test".to_string());
        credentials.refresh_token = Some("a".repeat(150));

        let provider = create_test_provider(config, credentials.clone());
        let ctx = CallContext {
            id: 1,
            credentials,
            token: "test_token".to_string(),
            trial: None,
        };
        let endpoint = Endpoint::by_name(EndpointName::Ide, "us-east-1");
        let headers = provider.build_headers(&ctx, "{}", 0, &endpoint).unwrap();

        assert_eq!(headers.get(CONTENT_TYPE).unwrap(), "application/json");
        assert_eq!(headers.get("x-amzn-codewhisperer-optout").unwrap(), "true");
        assert_eq!(headers.get("x-amzn-kiro-agent-mode").unwrap(), "vibe");
        assert!(
            headers
                .get(AUTHORIZATION)
                .unwrap()
                .to_str()
                .unwrap()
                .starts_with("Bearer ")
        );
        // Connection: close 已移除，启用 keep-alive 连接复用
        assert!(headers.get("connection").is_none());
    }

    #[test]
    fn test_is_monthly_request_limit_detects_reason() {
        let body = r#"{"message":"You have reached the limit.","reason":"MONTHLY_REQUEST_COUNT"}"#;
        assert!(KiroProvider::is_monthly_request_limit(body));
    }

    #[test]
    fn test_is_monthly_request_limit_nested_reason() {
        let body = r#"{"error":{"reason":"MONTHLY_REQUEST_COUNT"}}"#;
        assert!(KiroProvider::is_monthly_request_limit(body));
    }

    #[test]
    fn test_is_monthly_request_limit_false() {
        let body = r#"{"message":"nope","reason":"DAILY_REQUEST_COUNT"}"#;
        assert!(!KiroProvider::is_monthly_request_limit(body));
    }

    #[test]
    fn test_is_profile_arn_required_error_matches_upstream_message() {
        // 真实上游返回体（issue 场景：BuilderId 账号缺 profileArn）
        assert!(KiroProvider::is_profile_arn_required_error(
            r#"{"message":"profileArn is required for this request.","reason":null}"#
        ));
        assert!(KiroProvider::is_profile_arn_required_error(
            "400 Bad Request {\"message\":\"profileArn is required for this request.\"}"
        ));
        // 其他 400 不误判
        assert!(!KiroProvider::is_profile_arn_required_error(
            r#"{"message":"Invalid profileArn.","reason":null}"#
        ));
        assert!(!KiroProvider::is_profile_arn_required_error(""));
    }

    #[test]
    fn test_is_thinking_signature_invalid_matches_upstream_body() {
        // 线上实测返回体（伪造签名回传）
        assert!(KiroProvider::is_thinking_signature_invalid(
            r#"{"message":"messages.3.content.0: Invalid `signature` in `thinking` block","reason":"THINKING_SIGNATURE_INVALID"}"#
        ));
        assert!(!KiroProvider::is_thinking_signature_invalid(
            r#"{"message":"Improperly formed request.","reason":null}"#
        ));
    }

    #[test]
    fn test_strip_history_reasoning_removes_every_reasoning_content() {
        let body = serde_json::json!({
            "conversationState": {
                "history": [
                    {"userInputMessage": {"content": "q1"}},
                    {"assistantResponseMessage": {"content": "a1",
                        "reasoningContent": {"reasoningText": {"text": "", "signature": "s1"}}}},
                    {"userInputMessage": {"content": "q2"}},
                    {"assistantResponseMessage": {"content": "a2",
                        "reasoningContent": {"reasoningText": {"text": "t", "signature": "s2"}}}}
                ],
                "currentMessage": {"userInputMessage": {"content": "q3"}}
            }
        })
        .to_string();

        let stripped: serde_json::Value =
            serde_json::from_str(&KiroProvider::strip_history_reasoning(&body).unwrap()).unwrap();
        let history = stripped["conversationState"]["history"].as_array().unwrap();
        assert_eq!(history.len(), 4, "只删字段，不删消息");
        assert!(history.iter().all(|m| {
            m.pointer("/assistantResponseMessage/reasoningContent")
                .is_none()
        }));
        assert_eq!(history[3]["assistantResponseMessage"]["content"], "a2");
    }

    #[test]
    fn test_strip_history_reasoning_none_when_nothing_to_strip() {
        let body = serde_json::json!({
            "conversationState": {
                "history": [{"assistantResponseMessage": {"content": "a1"}}]
            }
        })
        .to_string();
        assert!(KiroProvider::strip_history_reasoning(&body).is_none());
        assert!(KiroProvider::strip_history_reasoning("not json").is_none());
    }

    #[test]
    fn test_rejected_history_index_parses_upstream_message() {
        assert_eq!(
            KiroProvider::rejected_history_index(
                r#"{"message":"messages.3.content.0: Invalid `signature` in `thinking` block","reason":"THINKING_SIGNATURE_INVALID"}"#
            ),
            Some(3)
        );
        assert_eq!(
            KiroProvider::rejected_history_index(
                r#"{"message":"Invalid signature","reason":"THINKING_SIGNATURE_INVALID"}"#
            ),
            None
        );
        assert_eq!(KiroProvider::rejected_history_index("not json"), None);
    }

    #[test]
    fn test_strip_history_reasoning_at_removes_only_that_entry() {
        let body = serde_json::json!({
            "conversationState": {
                "history": [
                    {"userInputMessage": {"content": "q1"}},
                    {"assistantResponseMessage": {"content": "a1",
                        "reasoningContent": {"reasoningText": {"text": "", "signature": "s1"}}}},
                    {"userInputMessage": {"content": "q2"}},
                    {"assistantResponseMessage": {"content": "a2",
                        "reasoningContent": {"reasoningText": {"text": "t", "signature": "s2"}}}}
                ]
            }
        })
        .to_string();

        let (stripped, signature) = KiroProvider::strip_history_reasoning_at(&body, 3).unwrap();
        assert_eq!(signature, "s2");
        let stripped: serde_json::Value = serde_json::from_str(&stripped).unwrap();
        let history = &stripped["conversationState"]["history"];
        assert!(
            history[1]
                .pointer("/assistantResponseMessage/reasoningContent")
                .is_some()
        );
        assert!(
            history[3]
                .pointer("/assistantResponseMessage/reasoningContent")
                .is_none()
        );

        // 下标落在 user 消息或越界：映射不符，不删
        assert!(KiroProvider::strip_history_reasoning_at(&body, 2).is_none());
        assert!(KiroProvider::strip_history_reasoning_at(&body, 9).is_none());
    }

    #[test]
    fn test_extract_agent_task_type_vibe_default() {
        assert_eq!(
            KiroProvider::extract_agent_task_type_from_request("{}"),
            "vibe"
        );
        assert_eq!(
            KiroProvider::extract_agent_task_type_from_request("invalid json"),
            "vibe"
        );
    }

    #[test]
    fn test_extract_agent_task_type_spectask() {
        let body = r#"{"conversationState":{"agentTaskType":"spectask","conversationId":"abc"}}"#;
        assert_eq!(
            KiroProvider::extract_agent_task_type_from_request(body),
            "spectask"
        );
    }

    #[test]
    fn test_extract_agent_task_type_vibe_explicit() {
        let body = r#"{"conversationState":{"agentTaskType":"vibe","conversationId":"abc"}}"#;
        assert_eq!(
            KiroProvider::extract_agent_task_type_from_request(body),
            "vibe"
        );
    }

    #[test]
    fn test_build_headers_spectask_mode() {
        let mut config = Config::default();
        config.region = "us-east-1".to_string();
        config.kiro_version = "0.8.0".to_string();

        let mut credentials = KiroCredentials::default();
        credentials.profile_arn = Some("arn:aws:sso::123456789:profile/test".to_string());
        credentials.refresh_token = Some("a".repeat(150));

        let provider = create_test_provider(config, credentials.clone());
        let ctx = CallContext {
            id: 1,
            credentials,
            token: "test_token".to_string(),
            trial: None,
        };
        let spectask_body = r#"{"conversationState":{"agentTaskType":"spectask"}}"#;
        let endpoint = Endpoint::by_name(EndpointName::Ide, "us-east-1");
        let headers = provider
            .build_headers(&ctx, spectask_body, 0, &endpoint)
            .unwrap();
        assert_eq!(headers.get("x-amzn-kiro-agent-mode").unwrap(), "spectask");
    }

    #[test]
    fn test_rewrite_profile_arn_overwrites_existing_field() {
        let body = r#"{"conversationState":{},"profileArn":"old-arn"}"#;
        let mut cred = KiroCredentials::default();
        cred.profile_arn = Some("arn:aws:sso::111:profile/new".to_string());
        let result = KiroProvider::rewrite_profile_arn(body, &cred);
        let v: serde_json::Value = serde_json::from_str(&result).unwrap();
        assert_eq!(
            v["profileArn"].as_str(),
            Some("arn:aws:sso::111:profile/new")
        );
    }

    #[test]
    fn test_rewrite_profile_arn_adds_field_when_missing() {
        // refresh_token 账号首次请求：body 无 profileArn，账号有 ARN → 应新增字段
        let body = r#"{"conversationState":{}}"#;
        let mut cred = KiroCredentials::default();
        cred.profile_arn = Some("arn:aws:sso::111:profile/new".to_string());
        let result = KiroProvider::rewrite_profile_arn(body, &cred);
        let v: serde_json::Value = serde_json::from_str(&result).unwrap();
        assert_eq!(
            v["profileArn"].as_str(),
            Some("arn:aws:sso::111:profile/new")
        );
    }

    #[test]
    fn test_rewrite_profile_arn_injects_social_arn_when_none() {
        // 无 profile_arn 且无 clientId/secret（视为 social）→ 注入固定 Social ARN
        let body = r#"{"conversationState":{},"profileArn":"some-arn"}"#;
        let cred = KiroCredentials::default(); // profile_arn / auth_method 均为 None
        let result = KiroProvider::rewrite_profile_arn(body, &cred);
        let v: serde_json::Value = serde_json::from_str(&result).unwrap();
        assert_eq!(v["profileArn"].as_str(), Some(SOCIAL_PROFILE_ARN));
    }

    #[test]
    fn test_rewrite_profile_arn_injects_builder_id_placeholder_for_idc_when_none() {
        // BuilderId 账号（auth_method 归一化为 idc，带 OIDC clientId/secret）缺 ARN
        // → 注入 Kiro IDE 官方占位符 ARN，而非移除字段
        let body = r#"{"conversationState":{}}"#;
        let mut cred = KiroCredentials::default();
        cred.auth_method = Some("idc".to_string());
        cred.client_id = Some("client".to_string());
        cred.client_secret = Some("secret".to_string());
        let result = KiroProvider::rewrite_profile_arn(body, &cred);
        let v: serde_json::Value = serde_json::from_str(&result).unwrap();
        assert_eq!(
            v["profileArn"].as_str(),
            Some(BUILDER_ID_PLACEHOLDER_PROFILE_ARN)
        );
    }

    #[test]
    fn test_rewrite_profile_arn_leaves_client_thinking_untouched() {
        // 只改 profileArn：converter 按客户端请求生成的 thinking 字段、文本标签前缀、
        // 未请求 thinking 的请求体，均原样发出（不注入、不剥离）
        let history = serde_json::json!([
            {"userInputMessage": {"content": format!("{TAG}\nSYSTEM RULES")}},
            {"assistantResponseMessage": {"content": "I will follow these instructions."}}
        ]);
        let with_thinking = serde_json::json!({
            "conversationState": {
                "history": history,
                "currentMessage": {"userInputMessage": {"modelId": "claude-opus-5.5"}}
            },
            "additionalModelRequestFields": {
                "thinking": {"type": "adaptive"},
                "output_config": {"effort": "low"}
            }
        });
        let without_thinking = serde_json::json!({
            "conversationState": {
                "currentMessage": {"userInputMessage": {"modelId": "claude-opus-5.5"}}
            },
            "additionalModelRequestFields": {"output_config": {"effort": "low"}}
        });

        for original in [with_thinking, without_thinking] {
            let result = KiroProvider::rewrite_profile_arn(
                &original.to_string(),
                &KiroCredentials::default(),
            );
            let mut v: serde_json::Value = serde_json::from_str(&result).unwrap();
            v.as_object_mut().unwrap().remove("profileArn");
            assert_eq!(v, original);
        }
    }

    const TAG: &str =
        "<thinking_mode>enabled</thinking_mode><max_thinking_length>24576</max_thinking_length>";

    #[test]
    fn test_fallback_infer_idc_when_oidc_creds_present() {
        // auth_method 缺失但带 OIDC clientId/secret → 推断为 idc → BuilderId 占位符
        let mut cred = KiroCredentials::default();
        cred.client_id = Some("c".to_string());
        cred.client_secret = Some("s".to_string());
        assert_eq!(
            KiroProvider::fallback_profile_arn(&cred),
            Some(BUILDER_ID_PLACEHOLDER_PROFILE_ARN)
        );
    }

    #[test]
    fn test_fallback_infer_social_when_no_oidc_creds() {
        // auth_method 缺失且无 OIDC 凭据 → 推断为 social → 固定 Social ARN
        let cred = KiroCredentials::default();
        assert_eq!(
            KiroProvider::fallback_profile_arn(&cred),
            Some(SOCIAL_PROFILE_ARN)
        );
    }

    #[test]
    fn test_fallback_unknown_auth_method_returns_none() {
        // 未知/未归一化 auth_method（external_idp、enterprise 等）→ None
        // 移除字段交由上游 400 触发 ProfileArnMissing 禁用
        for method in ["external_idp", "enterprise", "unknown"] {
            let mut cred = KiroCredentials::default();
            cred.auth_method = Some(method.to_string());
            assert_eq!(
                KiroProvider::fallback_profile_arn(&cred),
                None,
                "auth_method={method} 应返回 None"
            );
        }
    }

    #[test]
    fn test_rewrite_profile_arn_removes_field_for_external_idp_when_none() {
        // 企业 IdC 账号缺 ARN：真实 ARN 因租户而异，仍移除字段，
        // 由上游 400 触发 ProfileArnMissing 禁用逻辑
        let body = r#"{"conversationState":{},"profileArn":"some-arn"}"#;
        let mut cred = KiroCredentials::default();
        cred.auth_method = Some("external_idp".to_string());
        let result = KiroProvider::rewrite_profile_arn(body, &cred);
        let v: serde_json::Value = serde_json::from_str(&result).unwrap();
        assert!(v.get("profileArn").is_none());
    }

    #[test]
    fn test_rewrite_profile_arn_invalid_json_falls_back() {
        let body = "not-json";
        let mut cred = KiroCredentials::default();
        cred.profile_arn = Some("arn:aws:sso::111:profile/x".to_string());
        let result = KiroProvider::rewrite_profile_arn(body, &cred);
        assert_eq!(result, "not-json");
    }

    // -------- 多端点 LB: select_endpoint + amz_target 注入 --------

    #[test]
    fn test_select_endpoint_skips_throttled_buckets() {
        let mut config = Config::default();
        config.region = "us-east-1".to_string();
        config.upstream_api = UpstreamApi::GenerateAssistantResponse;
        let mut creds = KiroCredentials::default();
        creds.id = Some(1);
        creds.refresh_token = Some("a".repeat(150));
        let provider = create_test_provider(config, creds.clone());

        // 封禁 Ide 与 Runtime 两个桶
        provider
            .endpoint_registry
            .throttle(1, EndpointName::Ide, BUCKET_THROTTLE_DURATION);
        provider
            .endpoint_registry
            .throttle(1, EndpointName::Runtime, BUCKET_THROTTLE_DURATION);

        let picked = provider
            .select_endpoint(&creds, 0)
            .expect("应跳过封禁桶返回剩余端点");
        assert_eq!(picked.name, EndpointName::Codewhisperer);
    }

    #[test]
    fn test_select_endpoint_attempt_offset_rotates_endpoints() {
        let mut config = Config::default();
        config.region = "us-east-1".to_string();
        config.upstream_api = UpstreamApi::GenerateAssistantResponse;
        let mut creds = KiroCredentials::default();
        creds.id = Some(2);
        creds.refresh_token = Some("a".repeat(150));
        let provider = create_test_provider(config, creds.clone());

        // 4 桶均未封禁：attempt=0/1/2/3 应轮询 Ide/Runtime/Codewhisperer/Amazonq
        assert_eq!(
            provider.select_endpoint(&creds, 0).unwrap().name,
            EndpointName::Ide
        );
        assert_eq!(
            provider.select_endpoint(&creds, 1).unwrap().name,
            EndpointName::Runtime
        );
        assert_eq!(
            provider.select_endpoint(&creds, 2).unwrap().name,
            EndpointName::Codewhisperer
        );
        assert_eq!(
            provider.select_endpoint(&creds, 3).unwrap().name,
            EndpointName::Amazonq
        );
        // attempt=4 回卷到 Ide
        assert_eq!(
            provider.select_endpoint(&creds, 4).unwrap().name,
            EndpointName::Ide
        );
    }

    #[test]
    fn test_select_endpoint_returns_none_when_all_throttled() {
        let mut config = Config::default();
        config.region = "us-east-1".to_string();
        config.upstream_api = UpstreamApi::GenerateAssistantResponse;
        let mut creds = KiroCredentials::default();
        creds.id = Some(3);
        creds.refresh_token = Some("a".repeat(150));
        let provider = create_test_provider(config, creds.clone());

        // 封禁全部 4 桶
        for name in EndpointName::ALL {
            provider
                .endpoint_registry
                .throttle(3, name, BUCKET_THROTTLE_DURATION);
        }

        assert!(provider.select_endpoint(&creds, 0).is_none());
    }

    #[test]
    fn test_select_endpoint_respects_account_preferred_order() {
        let mut config = Config::default();
        config.region = "us-east-1".to_string();
        config.upstream_api = UpstreamApi::GenerateAssistantResponse;
        let mut creds = KiroCredentials::default();
        creds.id = Some(4);
        creds.refresh_token = Some("a".repeat(150));
        // 账号声明首选 Runtime
        creds.endpoint = Some(vec![EndpointName::Runtime]);
        let provider = create_test_provider(config, creds.clone());

        // attempt=0 应选 Runtime（首选在首）
        assert_eq!(
            provider.select_endpoint(&creds, 0).unwrap().name,
            EndpointName::Runtime
        );
        // attempt=1 跳过 Runtime → Ide（默认序下一个）
        assert_eq!(
            provider.select_endpoint(&creds, 1).unwrap().name,
            EndpointName::Ide
        );
    }

    #[test]
    fn test_build_headers_injects_amz_target_for_codewhisperer_endpoint() {
        let mut config = Config::default();
        config.region = "us-east-1".to_string();
        config.kiro_version = "0.8.0".to_string();
        let mut creds = KiroCredentials::default();
        creds.id = Some(5);
        creds.refresh_token = Some("a".repeat(150));

        let provider = create_test_provider(config, creds.clone());
        let ctx = CallContext {
            id: 5,
            credentials: creds,
            token: "tok".to_string(),
            trial: None,
        };
        let endpoint = Endpoint::by_name(EndpointName::Codewhisperer, "us-east-1");
        let headers = provider.build_headers(&ctx, "{}", 0, &endpoint).unwrap();

        assert_eq!(
            headers.get("x-amz-target").unwrap(),
            "AmazonCodeWhispererStreamingService.GenerateAssistantResponse"
        );
        assert_eq!(
            headers.get("host").unwrap(),
            "codewhisperer.us-east-1.amazonaws.com"
        );
    }

    #[test]
    fn test_build_headers_omits_amz_target_for_ide_endpoint() {
        let mut config = Config::default();
        config.region = "us-east-1".to_string();
        let mut creds = KiroCredentials::default();
        creds.id = Some(6);
        creds.refresh_token = Some("a".repeat(150));

        let provider = create_test_provider(config, creds.clone());
        let ctx = CallContext {
            id: 6,
            credentials: creds,
            token: "tok".to_string(),
            trial: None,
        };
        let endpoint = Endpoint::by_name(EndpointName::Ide, "us-east-1");
        let headers = provider.build_headers(&ctx, "{}", 0, &endpoint).unwrap();

        assert!(headers.get("x-amz-target").is_none());
        assert_eq!(headers.get("host").unwrap(), "q.us-east-1.amazonaws.com");
    }

    /// 最小 Kiro 请求体：history 首条为系统提示
    fn route_body(conversation: &str, system: Option<&str>, tools: &str, current: &str) -> String {
        let history = match system {
            Some(text) => serde_json::json!([
                {"userInputMessage": {"content": text, "modelId": "m"}},
                {"assistantResponseMessage": {"content": "ok"}}
            ]),
            None => serde_json::json!([]),
        };
        serde_json::json!({
            "conversationState": {
                "conversationId": conversation,
                "history": history,
                "currentMessage": {"userInputMessage": {
                    "content": current,
                    "modelId": "m",
                    "userInputMessageContext": {"tools": [{"toolSpecification": {"name": tools}}]}
                }}
            }
        })
        .to_string()
    }

    fn family(body: &str) -> Option<String> {
        KiroProvider::extract_route_keys_from_request(body)
            .unwrap()
            .prefix_family
    }

    #[test]
    fn test_prefix_family_shared_across_sessions_with_same_prefix() {
        let a = route_body("a", Some("system"), "Read", "hello");
        let b = route_body("b", Some("system"), "Read", "other task");

        let keys = KiroProvider::extract_route_keys_from_request(&a).unwrap();
        assert_eq!(keys.conversation, "a");
        assert!(keys.prefix_family.is_some());
        assert_eq!(keys.prefix_family, family(&b));
    }

    #[test]
    fn test_prefix_family_differs_by_system_or_tools() {
        let base = family(&route_body("a", Some("system"), "Read", "x"));
        assert_ne!(
            base,
            family(&route_body("a", Some("system 2"), "Read", "x"))
        );
        assert_ne!(base, family(&route_body("a", Some("system"), "Write", "x")));
    }

    #[test]
    fn test_prefix_family_absent_without_history() {
        assert_eq!(family(&route_body("a", None, "Read", "x")), None);
    }

    // -------- CreateResponse --------

    #[test]
    fn test_create_response_uses_runtime_endpoint_and_responses_path() {
        let mut config = Config::default();
        config.region = "us-east-1".to_string();
        let mut creds = KiroCredentials::default();
        creds.id = Some(5);
        creds.refresh_token = Some("a".repeat(150));
        let provider = create_test_provider(config, creds.clone());
        assert_eq!(provider.upstream_api(), UpstreamApi::CreateResponse);

        for attempt in 0..4 {
            let endpoint = provider.select_endpoint(&creds, attempt).unwrap();
            assert_eq!(endpoint.name, EndpointName::Runtime);
            assert_eq!(
                provider.base_url_for(&creds, &endpoint),
                "https://runtime.us-east-1.kiro.dev/v1/responses"
            );
        }

        // 唯一可用的 runtime 桶被封禁：本账号无端点可用
        provider
            .endpoint_registry
            .throttle(5, EndpointName::Runtime, BUCKET_THROTTLE_DURATION);
        assert!(provider.select_endpoint(&creds, 0).is_none());
    }

    fn throttled_route(credential_id: u64, endpoint: EndpointName) -> UpstreamRoute {
        UpstreamRoute {
            credential_id,
            endpoint,
            route_keys: None,
            model: None,
            attempt: 1,
        }
    }

    #[test]
    fn test_create_response_throttle_leaves_the_only_bucket_open() {
        let mut config = Config::default();
        config.region = "us-east-1".to_string();
        let mut creds = KiroCredentials::default();
        creds.id = Some(6);
        creds.refresh_token = Some("a".repeat(150));
        let provider = create_test_provider(config, creds.clone());
        assert_eq!(provider.upstream_api(), UpstreamApi::CreateResponse);

        provider.report_stream_throttled(&throttled_route(6, EndpointName::Runtime), "throttled");

        // 唯一的端点不封桶：限流冷却由账号层负责
        assert_eq!(
            provider.select_endpoint(&creds, 0).unwrap().name,
            EndpointName::Runtime
        );
    }

    #[test]
    fn test_generate_assistant_response_throttle_blocks_only_the_hit_bucket() {
        let mut config = Config::default();
        config.region = "us-east-1".to_string();
        config.upstream_api = UpstreamApi::GenerateAssistantResponse;
        let mut creds = KiroCredentials::default();
        creds.id = Some(7);
        creds.refresh_token = Some("a".repeat(150));
        let provider = create_test_provider(config, creds.clone());

        provider.report_stream_throttled(&throttled_route(7, EndpointName::Ide), "throttled");

        assert_eq!(
            provider.select_endpoint(&creds, 0).unwrap().name,
            EndpointName::Runtime
        );
    }

    #[test]
    fn test_build_create_response_headers() {
        let mut creds = KiroCredentials::default();
        creds.refresh_token = Some("a".repeat(150));
        creds.auth_method = Some("external_idp".to_string());
        let provider = create_test_provider(Config::default(), creds.clone());
        let ctx = CallContext {
            id: 1,
            credentials: creds,
            token: "test_token".to_string(),
            trial: None,
        };
        let endpoint = Endpoint::by_name(EndpointName::Runtime, "us-east-1");
        let request = crate::kiro::create_response::CreateResponseRequest {
            body: "{}".to_string(),
            origin: "AI_EDITOR".to_string(),
            profile_arn: Some("arn:aws:codewhisperer:us-east-1:1:profile/X".to_string()),
        };
        let headers = provider
            .build_create_response_headers(&ctx, &request, 1, &endpoint)
            .unwrap();

        assert_eq!(headers.get(CONTENT_TYPE).unwrap(), "application/json");
        assert_eq!(headers.get(AUTHORIZATION).unwrap(), "Bearer test_token");
        assert_eq!(headers.get("host").unwrap(), "runtime.us-east-1.kiro.dev");
        assert_eq!(headers.get("x-amzn-kiro-origin").unwrap(), "AI_EDITOR");
        assert_eq!(headers.get("x-amzn-codewhisperer-optout").unwrap(), "true");
        assert_eq!(
            headers.get("x-amzn-kiro-profile").unwrap(),
            "arn:aws:codewhisperer:us-east-1:1:profile/X"
        );
        assert_eq!(headers.get("TokenType").unwrap(), "EXTERNAL_IDP");
        assert_eq!(headers.get("x-amzn-kiro-attempt").unwrap(), "2;max=3");
        assert!(headers.get("x-amz-target").is_none());
        assert!(headers.get("amz-sdk-request").is_none());
    }

    #[test]
    fn test_create_response_user_agent_matches_kas_default_shape() {
        let mut config = Config::default();
        config.kiro_version = "1.4.236".to_string();
        let creds = KiroCredentials::default();
        let provider = create_test_provider(config, creds.clone());
        let ctx = CallContext {
            id: 1,
            credentials: creds,
            token: "test_token".to_string(),
            trial: None,
        };
        let endpoint = Endpoint::by_name(EndpointName::Runtime, "us-east-1");
        let request = crate::kiro::create_response::CreateResponseRequest {
            body: "{}".to_string(),
            origin: "AI_EDITOR".to_string(),
            profile_arn: None,
        };

        let headers = provider
            .build_create_response_headers(&ctx, &request, 0, &endpoint)
            .unwrap();
        let user_agent = headers.get("user-agent").unwrap().to_str().unwrap();

        assert!(user_agent.starts_with("KiroIDE 1.4.236 "));
        assert!(user_agent.ends_with(" KAS/0.66.119 acp-client/kiro-ide"));
        assert!(!user_agent.contains("aws-sdk-js"));
    }

    #[test]
    fn test_create_response_error_bodies_are_recognized() {
        let signature = r#"{"error":{"message":"messages.3.content.0: Invalid `signature` in `thinking` block","type":"invalid_request","code":"kiro:thinking_signature_invalid"}}"#;
        assert!(KiroProvider::is_thinking_signature_invalid(signature));
        assert_eq!(KiroProvider::rejected_history_index(signature), Some(3));

        assert!(KiroProvider::is_monthly_request_limit(
            r#"{"error":{"message":"limit","type":"insufficient_quota","code":"kiro:monthly_request_count"}}"#
        ));

        let rejected = crate::kiro::provider::UpstreamRejected::new(
            "流式",
            http::StatusCode::BAD_REQUEST,
            r#"{"error":{"message":"Input is too long.","type":"invalid_request"}}"#.to_string(),
        );
        assert_eq!(rejected.client_message(), "Input is too long.");
    }

    // -------- 强制灌号模式（端到端本地 mock server）--------

    fn hammer_cred(id: u64, token: &str) -> KiroCredentials {
        let mut creds = KiroCredentials::default();
        creds.id = Some(id);
        creds.access_token = Some(token.to_string());
        creds.refresh_token = Some("r".repeat(150));
        creds.expires_at = Some((chrono::Utc::now() + chrono::Duration::hours(1)).to_rfc3339());
        creds
    }

    fn hammer_request_body() -> String {
        serde_json::json!({
            "conversationState": {
                "conversationId": "conv-hammer-test",
                "history": [],
                "currentMessage": {
                    "userInputMessage": {
                        "content": "hi",
                        "modelId": "claude-sonnet-4.5",
                        "origin": "AI_EDITOR",
                        "userInputMessageContext": {}
                    }
                }
            }
        })
        .to_string()
    }

    async fn spawn_mock_upstream<F>(handler: F) -> String
    where
        F: Fn(http::HeaderMap) -> (http::StatusCode, String) + Send + Sync + 'static,
    {
        let handler = Arc::new(handler);
        let app = axum::Router::new().route(
            "/v1/responses",
            axum::routing::post(move |headers: http::HeaderMap| {
                let handler = Arc::clone(&handler);
                async move { handler(headers) }
            }),
        );
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        tokio::spawn(async move {
            let _ = axum::serve(listener, app).await;
        });
        format!("http://{addr}/v1/responses")
    }

    /// 暂停时钟在等待真实 socket 时会直接跳到下一个定时器（可能是几百秒后的请求超时）。
    /// 常驻一个短定时器，把每次跳变限制在它的周期内。
    fn limit_paused_clock_jumps() {
        const MAX_CLOCK_JUMP: std::time::Duration = std::time::Duration::from_millis(10);
        tokio::spawn(async {
            loop {
                tokio::time::sleep(MAX_CLOCK_JUMP).await;
            }
        });
    }

    fn create_hammer_provider(
        mut config: Config,
        creds: Vec<KiroCredentials>,
        mock_url: String,
    ) -> (
        KiroProvider,
        Arc<MultiTokenManager>,
        Arc<crate::model::throttle_log::ThrottleLogStore>,
    ) {
        config.region = "us-east-1".to_string();
        let tm = Arc::new(MultiTokenManager::new(config, creds, None, None, false).unwrap());
        let rpm = Arc::new(crate::model::rpm::RpmTracker::new());
        let throttle_log = Arc::new(crate::model::throttle_log::ThrottleLogStore::empty(
            std::env::temp_dir().join("hammer-test-throttle.json"),
        ));
        let mut provider = KiroProvider::new(Arc::clone(&tm))
            .with_rpm_tracker(rpm)
            .with_throttle_log_store(Arc::clone(&throttle_log));
        provider.base_url_override = Some(mock_url);
        (provider, tm, throttle_log)
    }

    #[tokio::test(start_paused = true)]
    async fn test_hammer_mode_ignores_retry_limit_and_cooldown_but_keeps_delay() {
        limit_paused_clock_jumps();
        let seen_tokens = Arc::new(parking_lot::Mutex::new(Vec::<String>::new()));
        let seen_attempts = Arc::new(parking_lot::Mutex::new(Vec::<String>::new()));
        let tokens_cb = Arc::clone(&seen_tokens);
        let attempts_cb = Arc::clone(&seen_attempts);

        let url = spawn_mock_upstream(move |headers| {
            let auth = headers
                .get(AUTHORIZATION)
                .and_then(|v| v.to_str().ok())
                .unwrap_or_default()
                .to_string();
            let attempt = headers
                .get("x-amzn-kiro-attempt")
                .and_then(|v| v.to_str().ok())
                .unwrap_or_default()
                .to_string();
            let mut list = tokens_cb.lock();
            list.push(auth);
            attempts_cb.lock().push(attempt);
            if list.len() <= 10 {
                (
                    http::StatusCode::TOO_MANY_REQUESTS,
                    r#"{"message":"throttled"}"#.to_string(),
                )
            } else {
                (http::StatusCode::OK, "ok".to_string())
            }
        })
        .await;

        let mut config = Config::default();
        // 极低本地 RPM 硬上限（2 RPM），验证强灌模式绕过拦截
        config.max_rpm_per_credential = 2;
        let (provider, tm, throttle_log) = create_hammer_provider(
            config,
            vec![hammer_cred(1, "tok-1"), hammer_cred(2, "tok-2")],
            url,
        );
        tm.set_hammer_mode(Some(true), Some(600));

        let started = tokio::time::Instant::now();
        let resp = provider
            .call_api_with_retry(&hammer_request_body(), false, false, &[])
            .await
            .unwrap();

        assert_eq!(resp.credential_id, 1);
        // 10 次限流退避：2 秒、3 秒，之后封顶 4 秒 ×8，合计 37 秒（另加前两次的抖动）
        let expected_total = std::time::Duration::from_secs(37)..std::time::Duration::from_secs(45);
        assert!(
            expected_total.contains(&started.elapsed()),
            "每次重回限流账号都应退避且单次不超过 4 秒，实际总耗时 {:?}",
            started.elapsed()
        );
        let tokens = seen_tokens.lock().clone();
        assert_eq!(tokens.len(), 11);
        assert!(
            tokens.iter().all(|t| t == "Bearer tok-1"),
            "未超时应始终粘在账号 #1"
        );
        assert!(
            seen_attempts
                .lock()
                .iter()
                .all(|a| matches!(a.as_str(), "1;max=3" | "2;max=3" | "3;max=3")),
            "强灌请求头 attempt 应夹紧在 1..=3: {:?}",
            *seen_attempts.lock()
        );
        // 强灌期间不计入账号健康度冷却，且限流日志每轮仅记 1 条
        let snap = tm.snapshot();
        assert_eq!(
            snap.entries[0].health_status,
            crate::kiro::token_manager::HealthStatus::Healthy
        );
        assert_eq!(throttle_log.get_paged(1, 1, 50).total, 1);
    }

    #[tokio::test(start_paused = true)]
    async fn test_hammer_mode_does_not_stack_backoffs_on_throttled_account() {
        limit_paused_clock_jumps();
        let hits = Arc::new(std::sync::atomic::AtomicUsize::new(0));
        let hits_cb = Arc::clone(&hits);

        // 一次 429 之后连续 8 次 503
        let url = spawn_mock_upstream(move |_| {
            match hits_cb.fetch_add(1, std::sync::atomic::Ordering::Relaxed) {
                0 => (http::StatusCode::TOO_MANY_REQUESTS, "throttled".to_string()),
                1..=8 => (http::StatusCode::SERVICE_UNAVAILABLE, "busy".to_string()),
                _ => (http::StatusCode::OK, "ok".to_string()),
            }
        })
        .await;

        let (provider, tm, _) =
            create_hammer_provider(Config::default(), vec![hammer_cred(1, "tok-1")], url);
        tm.set_hammer_mode(Some(true), Some(600));

        let started = tokio::time::Instant::now();
        provider
            .call_api_with_retry(&hammer_request_body(), false, false, &[])
            .await
            .unwrap();

        // 只等限流退避约 33 秒；叠加瞬态退避会超过 50 秒
        assert!(
            started.elapsed() < std::time::Duration::from_secs(40),
            "实际总耗时 {:?}",
            started.elapsed()
        );
    }

    #[tokio::test(start_paused = true)]
    async fn test_hammer_mode_switches_account_after_timeout_and_loops() {
        limit_paused_clock_jumps();
        let seen_tokens = Arc::new(parking_lot::Mutex::new(Vec::<String>::new()));
        let saw_second = Arc::new(std::sync::atomic::AtomicBool::new(false));
        let tokens_cb = Arc::clone(&seen_tokens);
        let saw_second_cb = Arc::clone(&saw_second);

        let url = spawn_mock_upstream(move |headers| {
            let auth = headers
                .get(AUTHORIZATION)
                .and_then(|v| v.to_str().ok())
                .unwrap_or_default()
                .to_string();
            tokens_cb.lock().push(auth.clone());
            if auth == "Bearer tok-2" {
                saw_second_cb.store(true, std::sync::atomic::Ordering::Relaxed);
                return (
                    http::StatusCode::TOO_MANY_REQUESTS,
                    r#"{"message":"throttled-2"}"#.to_string(),
                );
            }
            // 回绕再次轮到账号 #1 时成功
            if auth == "Bearer tok-1" && saw_second_cb.load(std::sync::atomic::Ordering::Relaxed) {
                return (http::StatusCode::OK, "ok-after-loop".to_string());
            }
            (
                http::StatusCode::TOO_MANY_REQUESTS,
                r#"{"message":"throttled-1"}"#.to_string(),
            )
        })
        .await;

        let (provider, tm, _) = create_hammer_provider(
            Config::default(),
            vec![hammer_cred(1, "tok-1"), hammer_cred(2, "tok-2")],
            url,
        );
        tm.set_hammer_mode(Some(true), Some(1));

        let resp = provider
            .call_api_with_retry(&hammer_request_body(), false, false, &[])
            .await
            .unwrap();
        assert_eq!(resp.credential_id, 1);

        let tokens = seen_tokens.lock().clone();
        let first_idx_tok2 = tokens.iter().position(|t| t == "Bearer tok-2").unwrap();
        let last_idx_tok2 = tokens.iter().rposition(|t| t == "Bearer tok-2").unwrap();
        assert!(first_idx_tok2 >= 2, "切号前应在 #1 多次重试: {tokens:?}");
        assert!(
            last_idx_tok2 > first_idx_tok2,
            "切到 #2 后也应多次重试直到超时再回绕: {tokens:?}"
        );
        assert_eq!(tokens.last().unwrap(), "Bearer tok-1");
    }

    #[tokio::test]
    async fn test_hammer_mode_does_not_pin_on_401_or_all_disabled() {
        let url = spawn_mock_upstream(move |headers| {
            let auth = headers
                .get(AUTHORIZATION)
                .and_then(|v| v.to_str().ok())
                .unwrap_or_default();
            if auth == "Bearer tok-1" {
                (http::StatusCode::UNAUTHORIZED, "unauthorized".to_string())
            } else {
                (http::StatusCode::OK, "ok".to_string())
            }
        })
        .await;

        let (provider, tm, _) = create_hammer_provider(
            Config::default(),
            vec![hammer_cred(1, "tok-1"), hammer_cred(2, "tok-2")],
            url,
        );
        tm.set_hammer_mode(Some(true), Some(15));

        let resp = provider
            .call_api_with_retry(&hammer_request_body(), false, false, &[])
            .await
            .unwrap();
        assert_eq!(resp.credential_id, 2, "遇到 401 应立即切号，不死磕");

        // 禁用所有账号：强灌开启时必须立刻返回 Err，不能死循环
        tm.set_disabled(1, true).await.unwrap();
        tm.set_disabled(2, true).await.unwrap();
        let err = provider
            .call_api_with_retry(&hammer_request_body(), false, false, &[])
            .await;
        assert!(err.is_err());
    }

    #[tokio::test(start_paused = true)]
    async fn test_hammer_mode_stops_when_disabled_mid_flight() {
        limit_paused_clock_jumps();
        let hits = Arc::new(std::sync::atomic::AtomicUsize::new(0));
        let hits_cb = Arc::clone(&hits);
        let tm_holder: Arc<parking_lot::Mutex<Option<Arc<MultiTokenManager>>>> =
            Arc::new(parking_lot::Mutex::new(None));
        let tm_cb = Arc::clone(&tm_holder);

        let url = spawn_mock_upstream(move |_| {
            let n = hits_cb.fetch_add(1, std::sync::atomic::Ordering::Relaxed) + 1;
            if n == 12
                && let Some(tm) = tm_cb.lock().as_ref()
            {
                tm.set_hammer_mode(Some(false), None);
            }
            (http::StatusCode::TOO_MANY_REQUESTS, "throttled".to_string())
        })
        .await;

        let (provider, tm, _) =
            create_hammer_provider(Config::default(), vec![hammer_cred(1, "tok-1")], url);
        *tm_holder.lock() = Some(Arc::clone(&tm));
        tm.set_hammer_mode(Some(true), Some(60));

        let err = provider
            .call_api_with_retry(&hammer_request_body(), false, false, &[])
            .await;
        assert!(err.is_err(), "中途关闭开关应立即退出重试并返回 429");
        assert_eq!(hits.load(std::sync::atomic::Ordering::Relaxed), 12);
    }
}
