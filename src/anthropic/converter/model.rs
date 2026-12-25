// Copyright (c) 2026 Harllan He. Licensed under MIT.
//! Anthropic 模型名 → Kiro 模型 ID 映射

use crate::model::live_models::{self, LiveModels, leading_alpha_run};
use crate::model::model_id::ClaudeModel;

/// 已由其他规则处理的模型家族，不参与按上游模型目录解析
const FAMILIES_RESOLVED_ELSEWHERE: [&str; 3] = ["claude", "gpt", "auto"];

/// 模型映射：将 Anthropic 模型名映射到 Kiro 模型 ID，上游模型目录取最近一次发布的快照
pub fn map_model(model: &str) -> Option<String> {
    map_model_with(model, &live_models::current())
}

/// `map_model` 的显式目录版本
///
/// - Claude 模型名按「家族 + 版本号」解析为规范 ID（如 `claude-sonnet-5-6` → `claude-sonnet-5.6`），
///   新代际无需改代码。上游没有的版本不会被改写成别的版本，由上游明确报错。
/// - 已退役代际（3.x、opus 4 / 4.1、haiku 4）和不带版本号的名字落到仍在服务的同家族模型，
///   见 `model_id::RETIRED_GENERATIONS`。
/// - 其他模型按上游模型目录解析：名字与某个上游 ID 相同就用它，否则取名字里出现的家族
///   （如 `glm`、`kimi`）在目录里最新的一个。
/// - 目录里找不到的剥离 `-thinking` 后透传，可用性交由上游判断。
pub(crate) fn map_model_with(model: &str, live: &LiveModels) -> Option<String> {
    if let Some(claude) = ClaudeModel::parse(model) {
        return Some(claude.upstream_id());
    }

    let model_lower = model.to_lowercase();
    if model_lower == "auto" {
        return Some("auto".to_string());
    }
    if model_lower.contains("gpt") {
        return map_gpt(model, &model_lower);
    }
    map_by_live_models(model, live).or_else(|| passthrough_model(model))
}

fn map_gpt(model: &str, model_lower: &str) -> Option<String> {
    if model_lower.contains("terra") {
        Some("gpt-5.6-terra".to_string())
    } else if model_lower.contains("luna") {
        Some("gpt-5.6-luna".to_string())
    } else if model_lower.contains("sol")
        || model_lower.contains("5.6")
        || model_lower.contains("5-6")
    {
        // 未指定具体变体（sol/terra/luna）时默认落到旗舰档 sol
        Some("gpt-5.6-sol".to_string())
    } else {
        // gpt-* 未命中已知变体：走开放透传兜底
        passthrough_model(model)
    }
}

/// 按上游模型目录解析非 Claude、非 gpt 的模型名
///
/// 例：目录有 `glm-5`、`kimi-k3` 时，`glm-4.6` → `glm-5`，`Kimi K3` → `kimi-k3`。
/// 目录里没有该家族（或目录还没发布）时返回 `None`。
fn map_by_live_models(model: &str, live: &LiveModels) -> Option<String> {
    let lowered = model.to_lowercase().replace("-thinking", "");
    let normalized = lowered.trim().replace(' ', "-");
    if let Some(id) = live.find_exact(&normalized) {
        return Some(id.to_string());
    }

    let family = normalized
        .split(|c: char| !c.is_ascii_alphanumeric())
        .map(leading_alpha_run)
        .find(|run| !FAMILIES_RESOLVED_ELSEWHERE.contains(run) && live.has_family(run))?;
    live.newest_in_family(family).map(str::to_string)
}

/// 开放透传兜底：对未命中内置规则的模型 ID 剥离 `-thinking` 后原样透传；
/// 空字符串仍返回 `None`（上层转为 `UnsupportedModel`）。
///
/// thinking 由 `req.thinking` / additionalModelRequestFields 单独控制，
/// 透传给上游的后端模型 ID 不应携带 `-thinking` 标记。
fn passthrough_model(model: &str) -> Option<String> {
    let stripped = model.replace("-thinking", "");
    let trimmed = stripped.trim();
    if trimmed.is_empty() {
        None
    } else {
        tracing::info!(target: "model_passthrough", original = %model, passthrough = %trimmed, "未知模型开放透传");
        Some(trimmed.to_string())
    }
}
