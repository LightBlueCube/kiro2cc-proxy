//! 重试与故障转移：端点选择（select_endpoint）与 call_api_with_retry 多账号多轮重试。
use std::time::Duration;

use tokio::time::{Instant, sleep, sleep_until};

use crate::kiro::affinity::RouteKeys;
use crate::kiro::create_response::to_create_response_request;
use crate::kiro::endpoint::{BUCKET_THROTTLE_DURATION, Endpoint, EndpointName, UpstreamApi};
use crate::kiro::model::credentials::KiroCredentials;
use crate::kiro::token_manager::{AccountError, AccountsCoolingDown, CallContext};
use crate::model::throttle_log::ThrottleContext;

use super::SignatureRepair;
use super::core::{KiroProvider, MAX_RETRIES_PER_CREDENTIAL, MAX_TOTAL_RETRIES};
use super::errors::{LOCAL_LIMIT_QUEUE, UpstreamRejected};

/// 一次请求内逐个删除坏签名的上限；仍被拒则删除全部历史推理
///
/// 坏签名通常成片出现（会话中途从别的服务切过来），单次请求只认领这么多，
/// 余下的由后续请求继续认领（认领结果由 handler 写入拒绝缓存）。
const MAX_TARGETED_SIGNATURE_STRIPS: usize = 4;

/// 签名被拒后逐个删除坏签名的进度
///
/// 上游每次只点名一个坏签名（`messages.N`）。删掉 `history[N]` 的推理后，下一次
/// 响应成功或点名别的位置，才能确认 N 确实是坏签名；仍点名 N 说明下标映射不符、
/// 删错了，此时放弃逐个删除，改为全部删除，且删错的那个不计入坏签名。
#[derive(Default)]
struct SignatureRepairState {
    /// 删改后的请求体（None = 原始请求体）
    body: Option<String>,
    /// 最近一次删除的 (history 下标, 签名)，待下一次响应确认
    unconfirmed: Option<(usize, String)>,
    outcome: SignatureRepair,
}

impl SignatureRepairState {
    /// 又一次被拒：确认上一次删除，再删下一个；返回 false 表示已无可删
    fn advance(&mut self, original_body: &str, error_body: &str) -> bool {
        if self.outcome.stripped_all {
            return false;
        }

        let rejected_index = KiroProvider::rejected_history_index(error_body);
        let mapping_holds = match self.unconfirmed.take() {
            Some((index, _)) if rejected_index == Some(index) => false,
            Some((_, signature)) => {
                self.outcome.rejected.push(signature);
                true
            }
            None => true,
        };

        let current = self.body.as_deref().unwrap_or(original_body);
        let within_budget = self.outcome.rejected.len() < MAX_TARGETED_SIGNATURE_STRIPS;
        let targeted = rejected_index
            .filter(|_| mapping_holds && within_budget)
            .and_then(|index| {
                KiroProvider::strip_history_reasoning_at(current, index)
                    .map(|(body, signature)| (index, body, signature))
            });
        if let Some((index, body, signature)) = targeted {
            self.body = Some(body);
            self.unconfirmed = Some((index, signature));
            return true;
        }

        let Some(body) = KiroProvider::strip_history_reasoning(current) else {
            return false;
        };
        self.body = Some(body);
        self.outcome.stripped_all = true;
        true
    }

    /// 请求成功：最近一次删除随之确认
    fn finish(mut self) -> SignatureRepair {
        if let Some((_, signature)) = self.unconfirmed.take() {
            self.outcome.rejected.push(signature);
        }
        self.outcome
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    /// 第 1..=n 轮 assistant 各带签名 s1..sn，位于 history 的奇数下标
    fn body_with_signatures(n: usize) -> String {
        let history: Vec<serde_json::Value> = (1..=n)
            .flat_map(|i| {
                [
                    serde_json::json!({"userInputMessage": {"content": format!("q{i}")}}),
                    serde_json::json!({"assistantResponseMessage": {"content": format!("a{i}"),
                        "reasoningContent": {"reasoningText": {"text": "", "signature": format!("s{i}")}}}}),
                ]
            })
            .collect();
        serde_json::json!({"conversationState": {"history": history}}).to_string()
    }

    fn rejection_at(index: usize) -> String {
        format!(
            r#"{{"message":"messages.{index}.content.0: Invalid `signature` in `thinking` block","reason":"THINKING_SIGNATURE_INVALID"}}"#
        )
    }

    fn remaining_signatures(state: &SignatureRepairState) -> Vec<String> {
        let body: serde_json::Value = serde_json::from_str(state.body.as_ref().unwrap()).unwrap();
        body["conversationState"]["history"]
            .as_array()
            .unwrap()
            .iter()
            .filter_map(|m| {
                m.pointer("/assistantResponseMessage/reasoningContent/reasoningText/signature")
                    .and_then(serde_json::Value::as_str)
                    .map(str::to_string)
            })
            .collect()
    }

    #[test]
    fn named_signatures_are_stripped_one_by_one_and_confirmed() {
        let original = body_with_signatures(3);
        let mut state = SignatureRepairState::default();

        assert!(state.advance(&original, &rejection_at(1)));
        assert_eq!(remaining_signatures(&state), ["s2", "s3"]);
        // 上游转而点名下一处：s1 确认是坏签名
        assert!(state.advance(&original, &rejection_at(5)));
        assert_eq!(remaining_signatures(&state), ["s2"]);

        let outcome = state.finish();
        assert_eq!(outcome.rejected, ["s1", "s3"]);
        assert!(!outcome.stripped_all);
    }

    #[test]
    fn same_index_named_again_falls_back_to_stripping_all() {
        // 删掉 history[1] 后上游仍点名 1：映射不符，删错的 s1 不算坏签名
        let original = body_with_signatures(2);
        let mut state = SignatureRepairState::default();
        assert!(state.advance(&original, &rejection_at(1)));
        assert!(state.advance(&original, &rejection_at(1)));
        assert!(remaining_signatures(&state).is_empty());

        let outcome = state.finish();
        assert!(outcome.rejected.is_empty());
        assert!(outcome.stripped_all);
    }

    #[test]
    fn unparsable_rejection_strips_all_and_then_gives_up() {
        let original = body_with_signatures(2);
        let mut state = SignatureRepairState::default();
        assert!(state.advance(&original, r#"{"reason":"THINKING_SIGNATURE_INVALID"}"#));
        assert!(state.outcome.stripped_all);
        // 全部删除后仍被拒：无可再删，交给普通 400 处理
        assert!(!state.advance(&original, &rejection_at(1)));
    }

    #[test]
    fn targeted_strips_stop_at_budget() {
        let original = body_with_signatures(MAX_TARGETED_SIGNATURE_STRIPS + 2);
        let mut state = SignatureRepairState::default();
        for round in 0..=MAX_TARGETED_SIGNATURE_STRIPS {
            assert!(state.advance(&original, &rejection_at(2 * round + 1)));
        }
        let outcome = state.finish();
        assert_eq!(outcome.rejected.len(), MAX_TARGETED_SIGNATURE_STRIPS);
        assert!(outcome.stripped_all);
    }
}

/// 强制灌号模式下单次等待的上限
const HAMMER_MAX_RETRY_DELAY: Duration = Duration::from_secs(4);

/// 强制灌号模式下当前粘住的账号及其计时与汇总计数
struct HammerPin {
    ctx: CallContext,
    started_at: Instant,
    throttled_attempts: u32,
    throttle_logged: bool,
}

impl HammerPin {
    fn new(ctx: CallContext) -> Self {
        Self {
            ctx,
            started_at: Instant::now(),
            throttled_attempts: 0,
            throttle_logged: false,
        }
    }
}

impl KiroProvider {
    /// 账号可用的端点中提供当前上游 API 的部分（保持账号配置的顺序）
    fn api_endpoints(&self, credentials: &KiroCredentials) -> Vec<Endpoint> {
        let api = self.upstream_api();
        let region = credentials.effective_api_region(self.token_manager.config());
        credentials
            .effective_endpoints(region)
            .into_iter()
            .filter(|endpoint| api.supports(endpoint.name))
            .collect()
    }

    #[cfg(test)]
    pub(crate) fn select_endpoint(
        &self,
        credentials: &KiroCredentials,
        attempt: usize,
    ) -> Option<Endpoint> {
        self.select_endpoint_with_bypass(credentials, attempt, false)
    }

    fn select_endpoint_with_bypass(
        &self,
        credentials: &KiroCredentials,
        attempt: usize,
        ignore_bucket_throttle: bool,
    ) -> Option<Endpoint> {
        let endpoints = self.api_endpoints(credentials);
        if endpoints.is_empty() {
            return None;
        }
        let len = endpoints.len();
        // 起点 attempt 偏移（attempt % len），轮询保证单账号内多次 attempt 走不同端点
        let start = attempt % len;
        if ignore_bucket_throttle {
            return Some(endpoints[start].clone());
        }
        for i in 0..len {
            let candidate = &endpoints[(start + i) % len];
            if !self
                .endpoint_registry
                .is_throttled(credentials.id.unwrap_or(0), candidate.name)
            {
                return Some(candidate.clone());
            }
        }
        None
    }

    /// 强制灌号模式的选号：优先避开本轮已超时的账号；
    /// 若全池都已灌过一轮，清空避让列表重新循环（多账号时避免连续选中刚超时的账号）。
    async fn acquire_hammer_context(
        &self,
        model: Option<&str>,
        bound_ids: &[u64],
        route_keys: Option<&RouteKeys>,
        avoid_ids: &mut Vec<u64>,
    ) -> anyhow::Result<CallContext> {
        let preferred = route_keys.and_then(|keys| self.affinity.preferred(keys));
        let (mut ctx, mut placement) = self
            .token_manager
            .acquire_for_request(model, bound_ids, preferred, avoid_ids, &[])
            .await?;

        if avoid_ids.contains(&ctx.id) {
            let just_timed_out = avoid_ids.last().copied();
            let can_avoid_repeat = avoid_ids.len() > 1 && just_timed_out == Some(ctx.id);
            avoid_ids.clear();
            if can_avoid_repeat {
                avoid_ids.push(ctx.id);
                if let Ok(next) = self
                    .token_manager
                    .acquire_for_request(model, bound_ids, preferred, avoid_ids, &[])
                    .await
                {
                    (ctx, placement) = next;
                }
            }
        }

        if let Some(keys) = route_keys {
            self.affinity.on_routed(keys, ctx.id, placement);
        }
        Ok(ctx)
    }

    /// 强制灌号收到 429 时的处理：粘住当前账号重试，超 `switch_after` 秒后切号。
    /// 返回 `true` 表示当前账号已超时并应释放粘号。
    fn on_hammer_429(
        &self,
        pin: &mut HammerPin,
        route: &super::UpstreamRoute,
        status: reqwest::StatusCode,
        body: &str,
        switch_after: Duration,
        switch_after_secs: u64,
    ) -> bool {
        let cred_id = route.credential_id;
        pin.throttled_attempts += 1;
        if !pin.throttle_logged {
            pin.throttle_logged = true;
            self.record_throttle_log(route, "api", status.as_u16(), body);
            tracing::info!(
                credential_id = cred_id,
                switch_after_secs,
                "强制灌号：账号 #{} 收到 429，退避后持续重试（超时 {}s 换号）",
                cred_id,
                switch_after_secs
            );
        }

        let elapsed = pin.started_at.elapsed();
        if elapsed >= switch_after {
            tracing::warn!(
                credential_id = cred_id,
                attempts = pin.throttled_attempts,
                elapsed_secs = format_args!("{:.1}", elapsed.as_secs_f64()),
                "强制灌号超时切换下一账号：账号 #{} 累计 429 {} 次（耗时 {:.1}s >= {}s）: {} {}",
                cred_id,
                pin.throttled_attempts,
                elapsed.as_secs_f64(),
                switch_after_secs,
                status,
                body
            );
            self.token_manager.report_throttled_for_rotation(cred_id);
            return true;
        }

        tracing::debug!(
            credential_id = cred_id,
            attempts = pin.throttled_attempts,
            elapsed_ms = elapsed.as_millis() as u64,
            "强制灌号继续重试同一账号（429）"
        );
        false
    }

    /// 内部方法：带重试逻辑的 API 调用
    ///
    /// 重试策略：
    /// - 每个账号最多重试 MAX_RETRIES_PER_CREDENTIAL 次
    /// - 总重试次数 = min(可用池大小 × 每账号重试次数, MAX_TOTAL_RETRIES)
    /// - 硬上限 9 次，避免无限重试
    /// - 当可用池 ≤ 1 时，仅重试 3 次并使用更长退避间隔
    /// - 单账号内 3 次 attempts 之间切换多端点（不消耗切账号配额）
    pub(crate) async fn call_api_with_retry(
        &self,
        request_body: &str,
        is_stream: bool,
        is_compact: bool,
        bound_ids: &[u64],
    ) -> anyhow::Result<super::ApiResponse> {
        // 模型感知路由：确保各账号的实际可用模型探测结果是新的。
        // 探测是全局共享的（缓存 + 串行锁），放在并发 permit 之前，
        // 避免冷启动时大量请求占着额度排队等探测
        let model = Self::extract_model_from_request(request_body);
        self.token_manager
            .refresh_model_support_if_stale(model.as_deref(), bound_ids)
            .await;

        // 流式请求的响应体在上游 200 headers 返回后仍持续生成，受 reqwest
        // 总超时约束，统一使用 `UPSTREAM_TIMEOUT_SECS` 长超时档；若使用较短
        // 档位会在长生成中途被掐断（历史分档背景见常量注释）
        let use_long_timeout = is_stream || is_compact;
        let effective_pool = if bound_ids.is_empty() {
            self.token_manager.total_count()
        } else {
            bound_ids.len()
        };
        let max_retries = (effective_pool * MAX_RETRIES_PER_CREDENTIAL).min(MAX_TOTAL_RETRIES);
        let small_pool = effective_pool <= 1;
        let mut last_error: Option<anyhow::Error> = None;
        let api_type = if is_stream { "流式" } else { "非流式" };

        // 会话亲和的键（模型信息已在上方提取）
        let route_keys = Self::extract_route_keys_from_request(request_body);
        // 本次请求内要避开的账号（上游限流、本地限额满、账号失败）：重试时避开，但不改动亲和绑定
        let mut throttled_in_request: Vec<u64> = Vec::new();
        // 其中被上游限流的账号：没有别的可换、重回它时须先退避
        let mut upstream_throttled: Vec<u64> = Vec::new();
        // 本地限额排队截止时刻：首次真正排队时起算，本请求内各次排队共用
        let mut queue_deadline: Option<Instant> = None;
        // 历史推理签名被拒后的请求体删改
        let mut signature_repair = SignatureRepairState::default();
        // 删改签名后的重试属请求内容问题，不占故障转移配额：每删改一次放宽一次上限
        let mut attempt_limit = max_retries;
        // 本次请求遇到过上游限流（429，或因限流跳过账号）：最终失败时按 429 告知客户端
        let mut throttled = false;
        // 瞬态错误后的退避：在下一轮开头、尚未持有任何 permit 时执行
        let mut backoff: Option<Duration> = None;
        // 本次请求内重回已限流账号的次数，决定限流退避档位
        let mut throttle_rehits = 0;
        // 强制灌号模式当前粘住的账号（开启时复用，超时/换号/关闭开关时释放）
        let mut hammer_pin: Option<HammerPin> = None;
        // 强灌模式下连续未发往上游的本地失败次数，防止全池配置缺失时无 IO 死循环
        let mut local_failures: usize = 0;

        for attempt in 0.. {
            let hammer = self.token_manager.hammer_mode();
            let hammering = hammer.enabled;
            let hammer_switch_after = Duration::from_secs(hammer.switch_after_secs);

            if !hammering {
                hammer_pin = None;
                if attempt >= attempt_limit {
                    break;
                }
            }
            // 强灌模式沿用正常的退避节奏，但单次等待封顶
            let max_delay = if hammering {
                HAMMER_MAX_RETRY_DELAY
            } else {
                Duration::MAX
            };
            if let Some(delay) = backoff.take() {
                sleep(delay.min(max_delay)).await;
            }

            // 选号或复用强灌粘住的账号
            let mut acquired_ctx = None;
            if hammering {
                if let Some(pin) = hammer_pin.as_ref()
                    && !self.token_manager.is_credential_enabled(pin.ctx.id)
                {
                    hammer_pin = None;
                }
                if hammer_pin.is_none() {
                    let ctx = self
                        .acquire_hammer_context(
                            model.as_deref(),
                            bound_ids,
                            route_keys.as_ref(),
                            &mut throttled_in_request,
                        )
                        .await?;
                    hammer_pin = Some(HammerPin::new(ctx));
                }
            } else {
                // 获取调用上下文（优先路由到会话亲和的账号）
                let preferred = route_keys
                    .as_ref()
                    .and_then(|keys| self.affinity.preferred(keys));
                // 新会话（无有效绑定）不绑到 RPM 软上限已满的账号；已绑定会话只受硬上限约束
                let is_new_session = route_keys
                    .as_ref()
                    .is_none_or(|keys| !self.affinity.is_bound(&keys.conversation));
                let soft_full = if is_new_session {
                    self.soft_rpm_full_credentials()
                } else {
                    Vec::new()
                };
                match self
                    .token_manager
                    .acquire_for_request(
                        model.as_deref(),
                        bound_ids,
                        preferred,
                        &throttled_in_request,
                        &soft_full,
                    )
                    .await
                {
                    Ok((ctx, placement)) => {
                        if let Some(keys) = &route_keys {
                            self.affinity.on_routed(keys, ctx.id, placement);
                        }
                        acquired_ctx = Some(ctx);
                    }
                    Err(e) => {
                        // 候选账号全部冷却：与本地限额共用排队截止时刻，等到最早一个账号可以试探再选号；
                        // 截止前等不到就直接返回，由 handler 按剩余等待时长回 429。等待不占重试次数
                        if let Some(cooling) = e.downcast_ref::<AccountsCoolingDown>() {
                            let deadline = *queue_deadline
                                .get_or_insert_with(|| Instant::now() + LOCAL_LIMIT_QUEUE);
                            let probe_at = Instant::now() + cooling.retry_after();
                            if probe_at > deadline {
                                return Err(e);
                            }
                            sleep_until(probe_at).await;
                            attempt_limit += 1;
                            continue;
                        }
                        last_error = Some(e);
                        continue;
                    }
                }
            }

            let ctx = match (&hammer_pin, &acquired_ctx) {
                (Some(pin), _) => &pin.ctx,
                (None, Some(ctx)) => ctx,
                (None, None) => unreachable!("选号分支必定产出 ctx 或提前退出"),
            };
            let cred_id = ctx.id;

            // 换到本次请求内未限流的账号立即发送；重回被上游限流的账号时先退避
            if upstream_throttled.contains(&cred_id) {
                sleep(Self::throttle_delay(throttle_rehits).min(max_delay)).await;
                throttle_rehits += 1;
            }

            // 选择下一个可用端点（单账号内轮询；强灌模式下忽略 30s 桶封禁）
            let endpoint =
                match self.select_endpoint_with_bypass(&ctx.credentials, attempt, hammering) {
                    Some(e) => e,
                    None => {
                        // 4 桶全封或无支持当前 API 的端点：避让并尝试其它账号
                        let endpoints: Vec<EndpointName> = self
                            .api_endpoints(&ctx.credentials)
                            .iter()
                            .map(|e| e.name)
                            .collect();
                        let ids = endpoints
                            .iter()
                            .map(|n| n.as_str())
                            .collect::<Vec<_>>()
                            .join(", ");
                        tracing::info!(
                            "[ENDPOINT] credential={} 端点全封（{}），避让并尝试其它账号",
                            cred_id,
                            ids
                        );
                        push_unique(&mut throttled_in_request, cred_id);
                        push_unique(&mut upstream_throttled, cred_id);
                        throttled = true;
                        let err = anyhow::anyhow!(
                            "All endpoints throttled for credential {} (tried: [{}])",
                            cred_id,
                            ids
                        );
                        if hammering {
                            hammer_pin = None;
                            local_failures += 1;
                            if local_failures >= effective_pool.max(1) {
                                return Err(err);
                            }
                        }
                        last_error = Some(err);
                        // 所有候选账号都已端点全封时，下一轮只能重回已限流账号，届时先退避等桶解封
                        continue;
                    }
                };
            tracing::debug!(
                "[ENDPOINT] credential={} attempt={} selected={:?} host={}",
                cred_id,
                attempt + 1,
                endpoint.name,
                endpoint.host
            );

            let url = self.base_url_for(&ctx.credentials, &endpoint);
            let current_body = signature_repair.body.as_deref().unwrap_or(request_body);
            let kiro_body = Self::rewrite_profile_arn(current_body, &ctx.credentials);
            // 强灌模式下将请求头中的 attempt 夹紧在 1..=MAX_RETRIES_PER_CREDENTIAL，避免发出反常的大序号
            let header_attempt = if hammering {
                attempt % MAX_RETRIES_PER_CREDENTIAL
            } else {
                attempt
            };
            // 签名删改、亲和、模型提取都基于 GenerateAssistantResponse 请求体；CreateResponse 在发送前才翻译
            let prepared = match self.upstream_api() {
                UpstreamApi::GenerateAssistantResponse => self
                    .build_headers(ctx, &kiro_body, header_attempt, &endpoint)
                    .map(|headers| (headers, kiro_body)),
                UpstreamApi::CreateResponse => {
                    let agent_mode = Self::extract_agent_task_type_from_request(&kiro_body);
                    // 翻译失败是请求体本身的问题，换号重试结果不变
                    let request = to_create_response_request(&kiro_body, agent_mode)?;
                    self.build_create_response_headers(ctx, &request, header_attempt, &endpoint)
                        .map(|headers| (headers, request.body))
                }
            };
            let (headers, effective_body) = match prepared {
                Ok(prepared) => prepared,
                Err(e) => {
                    if hammering {
                        hammer_pin = None;
                        local_failures += 1;
                        if local_failures >= effective_pool.max(1) {
                            return Err(e);
                        }
                    }
                    last_error = Some(e);
                    continue;
                }
            };

            // 发送请求
            let client = match self.client_for(&ctx.credentials, use_long_timeout) {
                Ok(c) => c,
                Err(e) => {
                    if hammering {
                        hammer_pin = None;
                        push_unique(&mut throttled_in_request, cred_id);
                        local_failures += 1;
                        if local_failures >= effective_pool.max(1) {
                            return Err(e);
                        }
                    }
                    last_error = Some(e);
                    continue;
                }
            };
            local_failures = 0;

            // 本地限额（每账号 RPM / 并发）：强灌模式绕过拦截（仍计实时 RPM/并发）；
            // 普通模式还有别的账号可换就换，否则排队。
            let credential_in_flight = if hammering {
                self.reserve_credential_unbounded(cred_id)
            } else {
                let can_switch = !small_pool && !throttled_in_request.contains(&cred_id);
                let reserved = match self.reserve_credential(cred_id, None).await {
                    Err(_) if !can_switch => {
                        let deadline = *queue_deadline
                            .get_or_insert_with(|| Instant::now() + LOCAL_LIMIT_QUEUE);
                        self.reserve_credential(cred_id, Some(deadline)).await
                    }
                    reserved => reserved,
                };
                match reserved {
                    Ok(guard) => guard,
                    Err(full) => {
                        throttled = true;
                        tracing::info!(
                            "[LOCAL-LIMIT] credential={} {}，{}",
                            cred_id,
                            full,
                            if can_switch {
                                "换下一账号"
                            } else {
                                "排队超时"
                            }
                        );
                        self.token_manager.report_throttled_for_rotation(cred_id);
                        // 本地限额满不是上游限流，不动亲和绑定：本次溢出到其它账号即可
                        push_unique(&mut throttled_in_request, cred_id);
                        last_error = Some(anyhow::anyhow!("账号 {} 本地限额：{}", cred_id, full));
                        if can_switch {
                            continue;
                        }
                        // 没有别的账号可换，且已排队到截止时刻
                        break;
                    }
                }
            };

            // 全局与单账号并发 permit：只覆盖本轮发送到拿到响应头，随本轮作用域结束释放。
            // 所有退避都在下一轮开头进行，等待期间不占槛位
            let _global_permit = self.concurrency_limit.acquire().await?;
            let _cred_permit = self.semaphore_for(cred_id).acquire_owned().await?;

            // 本轮遇瞬态错误时的退避。普通模式要求还有下一次尝试；
            // 强灌模式下已限流账号下一轮本就要等限流退避，不再叠加
            let needs_transient_backoff = if hammering {
                !upstream_throttled.contains(&cred_id)
            } else {
                attempt + 1 < attempt_limit
            };
            let transient_backoff = needs_transient_backoff.then(|| Self::retry_delay(attempt));

            // 请求体可能含敏感上下文，禁止整包入日志，只记录 URL 与长度（cr-result C6）
            tracing::debug!(
                "[KIRO-REQUEST] url={} body_len={}",
                url,
                effective_body.len()
            );
            let response = match client
                .post(&url)
                .headers(headers)
                .body(effective_body)
                .send()
                .await
            {
                Ok(resp) => resp,
                Err(e) => {
                    let e = anyhow::Error::from(e);
                    tracing::warn!(
                        "API 请求发送失败（尝试 {}/{}）: {:#}",
                        attempt + 1,
                        max_retries,
                        e
                    );
                    // 拿不到响应（账号代理失效、连接失败、超时等）：计入连续失败，满 3 次冷却；本请求内换号
                    hammer_pin = None;
                    self.token_manager
                        .report_unreachable(cred_id, AccountError::new(None, &format!("{e:#}")));
                    push_unique(&mut throttled_in_request, cred_id);
                    last_error = Some(e);
                    backoff = transient_backoff;
                    continue;
                }
            };

            let status = response.status();
            let route = super::UpstreamRoute {
                credential_id: cred_id,
                endpoint: endpoint.name,
                route_keys: route_keys.clone(),
                model: model.clone(),
                attempt: attempt as u32 + 1,
            };

            // 成功响应
            if status.is_success() {
                if let Some(pin) = hammer_pin.take()
                    && pin.throttled_attempts > 0
                {
                    let elapsed = pin.started_at.elapsed().as_secs_f64();
                    tracing::info!(
                        credential_id = cred_id,
                        throttled_attempts = pin.throttled_attempts,
                        elapsed_secs = format_args!("{:.1}", elapsed),
                        "强制灌号成功：账号 #{} 历经 {} 次 429 后成功（耗时 {:.1}s）",
                        cred_id,
                        pin.throttled_attempts,
                        elapsed
                    );
                }
                // 亲和绑定的限流计数要等响应完整产出才清零（UpstreamFeedback::completed）：
                // 响应头 200 后流中途仍可能被限流
                self.token_manager.report_success(cred_id);
                return Ok(super::ApiResponse {
                    response,
                    credential_id: cred_id,
                    signature_repair: signature_repair.finish(),
                    credential_in_flight,
                    route,
                });
            }

            // 失败响应：读取 body 用于日志/错误信息
            let body = response.text().await.unwrap_or_default();

            // 402 Payment Required 且额度用尽：禁用账号并故障转移
            if status.as_u16() == 402 && Self::is_monthly_request_limit(&body) {
                tracing::warn!(
                    "API 请求失败（额度已用尽，禁用账号并切换，尝试 {}/{}）: {} {}",
                    attempt + 1,
                    max_retries,
                    status,
                    body
                );

                hammer_pin = None;
                let has_available = self.token_manager.report_quota_exhausted(cred_id);
                if !has_available {
                    // 全局无可用账号：必须走 describe_unavailable 产出带
                    // QUOTA_EXHAUSTED_ALL_MARKER 的文案，否则这条错误串在
                    // handlers.rs 会被误判进 502 兜底，而非正确的 402。
                    anyhow::bail!(
                        "{}",
                        self.token_manager
                            .describe_unavailable(model.as_deref(), bound_ids)
                    );
                }

                last_error = Some(anyhow::anyhow!(
                    "{} API 请求失败: {} {}",
                    api_type,
                    status,
                    body
                ));
                continue;
            }

            // 400 Bad Request - 请求问题，重试/切换账号无意义；
            // 例外：企业 IdC 账号缺失 profileArn 属确定性配置缺陷——首即禁用
            // （ProfileArnMissing，不做失败计数）并故障转移到其他账号
            if status.as_u16() == 400 {
                if Self::is_profile_arn_required_error(&body) {
                    tracing::warn!(
                        "API 请求失败（账号缺少 profileArn，尝试 {}/{}）: {} {}",
                        attempt + 1,
                        max_retries,
                        status,
                        body
                    );
                    // 确定性配置缺陷：首即禁用（ProfileArnMissing），不做失败计数
                    hammer_pin = None;
                    let has_available = self.token_manager.report_profile_arn_missing(cred_id);
                    if let Some(ref store) = self.failure_log_store {
                        store.record(cred_id, "api", status.as_u16(), &body);
                    }
                    if !has_available {
                        anyhow::bail!(
                            "{} API 请求失败（所有账号已用尽）: {} {}",
                            api_type,
                            status,
                            body
                        );
                    }
                    last_error = Some(anyhow::anyhow!(
                        "{} API 请求失败: {} {}",
                        api_type,
                        status,
                        body
                    ));
                    continue;
                }
                // 历史推理签名无效（签名损坏或来自其他服务）：删掉被点名的签名立即重试。
                // 属请求内容问题，不计入账号失败、不退避；模型只是看不到那一轮的思考。
                if Self::is_thinking_signature_invalid(&body)
                    && signature_repair.advance(request_body, &body)
                {
                    tracing::warn!(
                        stripped_all = signature_repair.outcome.stripped_all,
                        "历史推理签名被上游拒绝，删除后重试: {}",
                        body
                    );
                    attempt_limit += 1;
                    last_error = Some(anyhow::anyhow!(
                        "{} API 请求失败: {} {}",
                        api_type,
                        status,
                        body
                    ));
                    continue;
                }
                return Err(UpstreamRejected::new(api_type, status, body).into());
            }

            // 401/403 - 更可能是账号/权限问题：计入失败并允许故障转移
            if matches!(status.as_u16(), 401 | 403) {
                tracing::warn!(
                    "API 请求失败（可能为账号错误，尝试 {}/{}）: {} {}",
                    attempt + 1,
                    max_retries,
                    status,
                    body
                );

                hammer_pin = None;
                let has_available = self
                    .token_manager
                    .report_failure(cred_id, AccountError::new(Some(status.as_u16()), &body));
                push_unique(&mut throttled_in_request, cred_id);
                if let Some(ref store) = self.failure_log_store {
                    store.record(cred_id, "api", status.as_u16(), &body);
                }
                if !has_available {
                    anyhow::bail!(
                        "{} API 请求失败（所有账号已用尽）: {} {}",
                        api_type,
                        status,
                        body
                    );
                }

                last_error = Some(anyhow::anyhow!(
                    "{} API 请求失败: {} {}",
                    api_type,
                    status,
                    body
                ));
                continue;
            }

            // 429 Too Many Requests - 强灌模式粘号重试（超时换号）；
            // 普通模式账号与端点桶记账，下一轮避开该账号（没有别的可换时退避重回）
            if status.as_u16() == 429 {
                throttled = true;
                last_error = Some(anyhow::anyhow!(
                    "{} API 请求失败: {} {}",
                    api_type,
                    status,
                    body
                ));
                if hammering {
                    push_unique(&mut upstream_throttled, cred_id);
                    let timed_out = hammer_pin.as_mut().is_some_and(|pin| {
                        self.on_hammer_429(
                            pin,
                            &route,
                            status,
                            &body,
                            hammer_switch_after,
                            hammer.switch_after_secs,
                        )
                    });
                    if timed_out {
                        push_unique(&mut throttled_in_request, cred_id);
                        hammer_pin = None;
                    }
                    continue;
                }
                tracing::warn!(
                    "API 请求失败（上游限流，{}重试，尝试 {}/{}）: {} {}",
                    if small_pool {
                        "单账号延长间隔"
                    } else {
                        "切换账号"
                    },
                    attempt + 1,
                    attempt_limit,
                    status,
                    body
                );
                self.note_upstream_throttle(&route, "api", status.as_u16(), &body);
                push_unique(&mut throttled_in_request, cred_id);
                push_unique(&mut upstream_throttled, cred_id);
                continue;
            }

            // 408/5xx - 瞬态上游错误：重试但不禁用或切换账号
            // （避免 502 high load 等瞬态错误把所有账号锁死；强灌模式下超时仍切号）
            if status.as_u16() == 408 || status.is_server_error() {
                tracing::warn!(
                    "API 请求失败（上游瞬态错误，尝试 {}/{}）: {} {}",
                    attempt + 1,
                    attempt_limit,
                    status,
                    body
                );
                last_error = Some(anyhow::anyhow!(
                    "{} API 请求失败: {} {}",
                    api_type,
                    status,
                    body
                ));
                if let Some(pin) = hammer_pin.as_ref()
                    && pin.started_at.elapsed() >= hammer_switch_after
                {
                    tracing::warn!(
                        credential_id = cred_id,
                        elapsed_secs =
                            format_args!("{:.1}", pin.started_at.elapsed().as_secs_f64()),
                        "强制灌号遇上游 {} 超时（{:.1}s >= {}s），切换下一账号",
                        status,
                        pin.started_at.elapsed().as_secs_f64(),
                        hammer.switch_after_secs
                    );
                    push_unique(&mut throttled_in_request, cred_id);
                    hammer_pin = None;
                }
                backoff = transient_backoff;
                continue;
            }

            // 其他 4xx - 通常为请求/配置问题：直接返回，不计入账号失败
            if status.is_client_error() {
                return Err(UpstreamRejected::new(api_type, status, body).into());
            }

            // 兜底：当作可重试的瞬态错误处理（不切换账号）
            tracing::warn!(
                "API 请求失败（未知错误，尝试 {}/{}）: {} {}",
                attempt + 1,
                max_retries,
                status,
                body
            );
            last_error = Some(anyhow::anyhow!(
                "{} API 请求失败: {} {}",
                api_type,
                status,
                body
            ));
            if let Some(pin) = hammer_pin.as_ref()
                && pin.started_at.elapsed() >= hammer_switch_after
            {
                push_unique(&mut throttled_in_request, cred_id);
                hammer_pin = None;
            }
            backoff = transient_backoff;
        }

        // 所有重试都失败
        let last_error = last_error.unwrap_or_else(|| {
            anyhow::anyhow!(
                "{} API 请求失败：已达到最大重试次数（{}次）",
                api_type,
                attempt_limit
            )
        });
        // 遇到过限流就按 429 收尾：最后一次尝试可能是「本地限额满」「端点全封」等不带
        // 429 字样的错误，按它分类会变成 502，客户端不会自动重试
        if throttled {
            return Err(anyhow::anyhow!(
                "{api_type} API 请求失败（限流）: 429 Too Many Requests；最后一次错误: {last_error}"
            ));
        }
        Err(last_error)
    }

    /// 写入限流日志（含实时 RPM / 在途并发上下文）
    fn record_throttle_log(
        &self,
        route: &super::UpstreamRoute,
        request_type: &str,
        status_code: u16,
        body: &str,
    ) {
        let Some(store) = &self.throttle_log_store else {
            return;
        };
        let id = route.credential_id;
        let context = ThrottleContext {
            credential_rpm: self.rpm_tracker.as_ref().map(|rpm| rpm.credential_rpm(id)),
            credential_in_flight: self
                .rpm_tracker
                .as_ref()
                .map(|rpm| rpm.credential_in_flight(id)),
            attempt: Some(route.attempt),
            model: route.model.clone(),
        };
        store.record(
            id,
            request_type,
            status_code,
            body,
            Some(route.endpoint.as_str()),
            context,
        );
    }

    /// 上游限流记账：账号限流计数与轮转偏移、端点桶封禁、会话亲和限流计数、限流日志
    fn note_upstream_throttle(
        &self,
        route: &super::UpstreamRoute,
        request_type: &str,
        status_code: u16,
        body: &str,
    ) {
        let id = route.credential_id;
        self.token_manager.report_throttled(id);
        self.token_manager.report_throttled_for_rotation(id);
        // 端点级：封禁命中桶（不动其它桶）；只有一个端点时不封，限流冷却交给账号层
        if self.upstream_api().rotates_endpoints() {
            self.endpoint_registry
                .throttle(id, route.endpoint, BUCKET_THROTTLE_DURATION);
        }
        if let Some(keys) = &route.route_keys {
            self.affinity.on_upstream_throttled(&keys.conversation, id);
        }
        self.record_throttle_log(route, request_type, status_code, body);
    }

    /// 流中途收到限流帧（响应头已是 200，无法再换号重试）：与 HTTP 429 同样记账，
    /// 让后续请求避让该账号与端点
    pub(super) fn report_stream_throttled(&self, route: &super::UpstreamRoute, message: &str) {
        tracing::warn!(
            credential_id = route.credential_id,
            endpoint = route.endpoint.as_str(),
            "上游流中途限流: {}",
            message
        );
        self.note_upstream_throttle(route, "stream", 200, message);
    }
}

pub(super) fn push_unique(ids: &mut Vec<u64>, id: u64) {
    if !ids.contains(&id) {
        ids.push(id);
    }
}
