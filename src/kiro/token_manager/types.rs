//! MultiTokenManager 类型定义：凭据快照（CredentialEntrySnapshot）、管理器快照与多账号管理器主体结构。
use super::catalog::ModelCatalog;
use super::entry::{AccountError, CredentialEntry, DisabledReason, HealthStatus};
use super::trial::TrialLease;
use crate::http_client::ProxyConfig;
use crate::kiro::model::credentials::KiroCredentials;
use std::path::PathBuf;
use std::sync::atomic::AtomicBool;
use std::sync::atomic::AtomicU32;
use tokio::sync::Mutex as TokioMutex;

use crate::model::config::Config;
use parking_lot::Mutex;
use serde::Serialize;
use std::collections::{HashMap, HashSet};
use std::sync::atomic::AtomicU64;
use std::time::{Duration as StdDuration, Instant};

// ============================================================================

/// 健康状态的判定依据（近期上游失败），供管理页解释账号为何变色
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct HealthDetail {
    /// 最近 10 分钟上游限流次数
    pub recent_throttle_count: u32,
    /// 最近 10 分钟上游响应异常结束次数（空响应、流内错误帧或截断、thinking 后无正文结束）
    pub recent_abnormal_count: u32,
    /// 连续上游失败次数（一次正常完成的响应即清零）
    pub consecutive_failures: u32,
    /// 不健康时冷却期剩余秒数（限流冷却与试探等待的较大者）；其它状态为 None
    #[serde(skip_serializing_if = "Option::is_none")]
    pub cooldown_remaining_secs: Option<u64>,
    /// 请求发送连续失败导致的冷却剩余秒数（面板显示为异常，区别于限流冷却）；不在此冷却时为 None
    #[serde(skip_serializing_if = "Option::is_none")]
    pub unreachable_cooldown_secs: Option<u64>,
    /// 冷却中距下一次放出试探的剩余秒数；不在冷却中为 None
    #[serde(skip_serializing_if = "Option::is_none")]
    pub probe_wait_secs: Option<u64>,
}

/// 账号条目快照（用于 Admin API 读取）
#[derive(Debug, Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct CredentialEntrySnapshot {
    /// 账号唯一 ID
    pub id: u64,
    /// 优先级
    pub priority: u32,
    /// 是否被禁用
    pub disabled: bool,
    /// 连续失败次数
    pub failure_count: u32,
    /// 认证方式
    pub auth_method: Option<String>,
    /// 是否有 Profile ARN
    pub has_profile_arn: bool,
    /// OIDC Client ID（IdC / external_idp 账号；非机密，编辑弹窗只读展示用）
    #[serde(skip_serializing_if = "Option::is_none")]
    pub client_id: Option<String>,
    /// Profile ARN（非机密，编辑弹窗只读展示用）
    #[serde(skip_serializing_if = "Option::is_none")]
    pub profile_arn: Option<String>,
    /// 账号级 Machine ID（非机密，编辑弹窗只读展示用）
    #[serde(skip_serializing_if = "Option::is_none")]
    pub machine_id: Option<String>,
    /// Token 过期时间
    pub expires_at: Option<String>,
    /// refreshToken 的 SHA-256 哈希（用于前端重复检测）
    pub refresh_token_hash: Option<String>,
    /// 用户邮箱（用于前端显示）
    pub email: Option<String>,
    /// 用户昵称/备注名（用于前端显示）
    pub nickname: Option<String>,
    /// 登录来源 / IdP 标识（social 账号存 Google / GitHub；external_idp 存 AzureAD 等）
    #[serde(skip_serializing_if = "Option::is_none")]
    pub provider: Option<String>,
    /// 账号级 Auth Region（用于 Token 刷新；未配置时回退全局）
    #[serde(skip_serializing_if = "Option::is_none")]
    pub auth_region: Option<String>,
    /// 账号级 API Region（用于 API 请求；未配置时回退全局）
    #[serde(skip_serializing_if = "Option::is_none")]
    pub api_region: Option<String>,
    /// API 调用成功次数
    pub success_count: u64,
    /// 最后一次 API 调用时间（RFC3339 格式）
    pub last_used_at: Option<String>,
    /// Token 刷新连续失败次数
    pub refresh_failure_count: u32,
    /// 是否配置了账号级代理
    pub has_proxy: bool,
    /// 代理 URL（用于前端展示）
    #[serde(skip_serializing_if = "Option::is_none")]
    pub proxy_url: Option<String>,
    /// 健康状态
    pub health_status: HealthStatus,
    /// 健康状态的判定依据
    pub health_detail: HealthDetail,
    /// 被限流次数（429 响应，累计）
    pub throttle_count: u64,
    /// 禁用原因（manual / too_many_failures / quota_exceeded / invalid_refresh_token /
    /// too_many_refresh_failures）；None = 未禁用。Admin 面板据此区分「已禁用」与「额度已用尽」
    #[serde(skip_serializing_if = "Option::is_none")]
    pub disabled_reason: Option<DisabledReason>,
    /// 本轮连续失败中最近一次账号报错；None = 无
    #[serde(skip_serializing_if = "Option::is_none")]
    pub last_error: Option<AccountError>,
    /// 因连续拒答处于冷却期的模型
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub model_restrictions: Vec<ModelRestriction>,
}

/// 账号某个模型因连续拒答处于冷却期（期间该模型的请求换用其它账号）
#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct ModelRestriction {
    /// 模型 ID（小写）
    pub model: String,
    pub remaining_secs: u64,
    /// 最近一次拒答的上游说明原文
    pub message: String,
}

/// 账号管理器状态快照
#[derive(Debug, Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct ManagerSnapshot {
    /// 账号条目列表
    pub entries: Vec<CredentialEntrySnapshot>,
    /// 当前活跃账号 ID
    pub current_id: u64,
    /// 总账号数量
    pub total: usize,
    /// 可用账号数量
    pub available: usize,
}

/// 多账号 Token 管理器
///
/// 支持多个账号的管理，实现固定优先级 + 故障转移策略
/// 故障统计基于 API 调用结果，而非 Token 刷新结果
pub struct MultiTokenManager {
    pub(crate) config: Config,
    pub(crate) proxy: Option<ProxyConfig>,
    /// 账号条目列表
    pub(crate) entries: Mutex<Vec<CredentialEntry>>,
    /// 当前活动账号 ID
    pub(crate) current_id: Mutex<u64>,
    /// Token 刷新锁，确保同一时间只有一个刷新操作
    pub(crate) refresh_lock: TokioMutex<()>,
    /// 身份更新锁，避免 Token 刷新期间修改认证身份而丢失轮换结果
    pub(crate) credential_identity_lock: TokioMutex<()>,
    /// 账号管理操作锁，避免启用校验期间被并发禁用、更新或删除
    pub(crate) credential_admin_lock: TokioMutex<()>,
    /// 账号文件路径（用于回写）
    pub(crate) credentials_path: Option<PathBuf>,
    /// 是否为多账号格式（数组格式才回写）
    pub(crate) is_multiple_format: AtomicBool,
    /// 负载均衡模式（运行时可修改）
    pub(crate) load_balancing_mode: Mutex<String>,
    /// 最近一次统计持久化时间（用于 debounce）
    pub(crate) last_stats_save_at: Mutex<Option<Instant>>,
    /// 统计数据是否有未落盘更新
    pub(crate) stats_dirty: AtomicBool,
    /// Round-Robin 计数器（balanced 模式下用于均匀轮转账号）
    pub(crate) rr_counter: AtomicU64,
    /// 持久化串行锁：串行化 credentials/stats 的序列化+写盘，避免多路径并发交错写
    pub(crate) persist_lock: Mutex<()>,
    /// 历史最大账号 ID（单调递增，跨账号删除/重启持久化，防止 ID 被复用导致
    /// 新账号继承已删除旧账号的用量/失败/限流历史记录）
    pub(crate) next_id_counter: AtomicU64,
    /// 每账号 RPM 上限（运行时可经 Admin API 热切换；0 = 不限）。
    /// 独立于 config 持久化值，避免为热切换引入 Config 内部可变性
    pub(crate) max_rpm_per_credential: AtomicU32,
    /// 每账号 RPM 软上限（新会话不绑定到达到它的账号；运行时可热切换；0 = 关闭）
    pub(crate) soft_rpm_per_credential: AtomicU32,
    /// 优先级模式下最高一档全部达到软上限时，新会话是否落到下一档（运行时可热切换）
    pub(crate) soft_rpm_spill_to_lower_priority: AtomicBool,
    /// 选号是否无视账号冷却与降级（Admin API 开关）；仅运行时，不持久化，重启后关闭
    pub(crate) ignore_health: AtomicBool,
    /// 是否开启强制灌号模式（Admin API 开关）；仅运行时，不持久化，重启后关闭
    pub(crate) hammer_mode: AtomicBool,
    /// 强制灌号模式下单个账号超时切换下一账号的秒数（仅运行时，默认 15s）
    pub(crate) hammer_switch_secs: AtomicU64,
    /// 每账号并发上限（运行时可经 Admin API 热切换；0 = 不限）
    pub(crate) max_concurrency_per_credential: AtomicU32,
    /// 每账号实际可用模型缓存（账号 ID → 上游 ListAvailableModels 结果），
    /// 用于按模型路由；仅在内存中，重启后按需重新探测。
    /// 锁序：可在持有 `entries` 时获取，但它是叶子锁，持有期间不得再获取其它锁
    pub(crate) model_support: Mutex<HashMap<u64, ModelSupport>>,
    /// 串行化模型可用性探测，避免并发请求对同一批账号重复探测
    pub(crate) model_support_refresh_lock: TokioMutex<()>,
    /// 各账号的模型列表及其并集（Admin 模型页与 `/v1/models` 的数据来源）；仅在内存中
    pub(crate) model_catalog: ModelCatalog,
    /// 串行化模型目录刷新，避免并发请求对同一批账号重复拉取
    pub(crate) model_catalog_refresh_lock: TokioMutex<()>,
}

/// 单个账号的模型可用性探测结果
pub(crate) struct ModelSupport {
    /// 小写模型 ID 集合；`None` 表示探测失败或返回空列表（视为未知，不据此排除账号）
    pub(crate) models: Option<HashSet<String>>,
    /// 探测时间
    pub(crate) checked_at: Instant,
}

impl ModelSupport {
    /// 探测结果是否仍在有效期内（成功结果长期有效，失败结果很快重试）
    pub(crate) fn is_fresh(&self) -> bool {
        let ttl = if self.models.is_some() {
            MODEL_SUPPORT_TTL
        } else {
            MODEL_SUPPORT_FAILURE_TTL
        };
        self.checked_at.elapsed() < ttl
    }
}

/// 模型可用性探测结果的有效期（账号模型权限极少变化）
pub(crate) const MODEL_SUPPORT_TTL: StdDuration = StdDuration::from_secs(30 * 60);
/// 探测失败后的重试间隔（避免上游异常时每个请求都重复探测）
pub(crate) const MODEL_SUPPORT_FAILURE_TTL: StdDuration = StdDuration::from_secs(2 * 60);

/// 强制灌号模式：默认单账号超时切换秒数与合法范围
pub const DEFAULT_HAMMER_SWITCH_SECS: u64 = 15;
pub const MIN_HAMMER_SWITCH_SECS: u64 = 1;
pub const MAX_HAMMER_SWITCH_SECS: u64 = 600;

/// 强制灌号模式运行时状态（重启后自动关闭）
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct HammerModeState {
    pub enabled: bool,
    pub switch_after_secs: u64,
}

/// 每个账号最大 API 调用失败次数
pub(crate) const MAX_FAILURES_PER_CREDENTIAL: u32 = 3;
/// 「范围内全部账号均因额度用尽而不可用」的机器可识别标记
///
/// 由 `describe_unavailable` 写入错误消息，供 HTTP 层映射为 402 而非 502 —— 额度耗尽
/// 当月不可恢复，若按 5xx 返回会让客户端把它当作瞬态故障反复重试。
pub const QUOTA_EXHAUSTED_ALL_MARKER: &str = "QUOTA_EXHAUSTED_ALL";
/// 统计数据持久化防抖间隔
pub(crate) const STATS_SAVE_DEBOUNCE: StdDuration = StdDuration::from_secs(30);
pub(crate) const TOKEN_REFRESH_COOLDOWN: StdDuration = StdDuration::from_secs(30);

/// 本次选号结果与会话亲和偏好的关系（见 [`MultiTokenManager::acquire_for_request`]）
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Placement {
    /// 落在偏好账号上
    Preferred,
    /// 偏好账号本次请求内被避让（限流、本地限额满、账号失败），临时换到其它账号
    Spilled,
    /// 没有偏好账号，或偏好账号不在候选集里（不可用、不支持该模型等）
    Fresh,
}

/// API 调用上下文
///
/// 绑定特定账号的调用上下文，确保 token、credentials 和 id 的一致性
/// 用于解决并发调用时 current_id 竞态问题
#[derive(Clone)]
pub struct CallContext {
    /// 账号 ID（用于 report_success/report_failure）
    pub id: u64,
    /// 账号信息（用于构建请求头）
    pub credentials: KiroCredentials,
    /// 访问 Token
    pub token: String,
    /// 账号待验证时占用的试验名额；随上下文丢弃（拿到响应头或放弃这次尝试）释放
    #[allow(dead_code)] // 只为持有名额，不读取
    pub trial: Option<TrialLease>,
}
