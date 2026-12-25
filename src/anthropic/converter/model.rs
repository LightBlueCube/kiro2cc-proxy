// Copyright (c) 2026 Harllan He. Licensed under MIT.
//! Anthropic 模型名 → Kiro 模型 ID 映射

use crate::model::model_id::ClaudeModel;

/// 模型映射：将 Anthropic 模型名映射到 Kiro 模型 ID
///
/// - Claude 模型名按「家族 + 版本号」解析为规范 ID（如 `claude-sonnet-5-6` → `claude-sonnet-5.6`），
///   新代际无需改代码。上游没有的版本不会被改写成别的版本，由上游明确报错。
/// - 已退役代际（3.x、opus 4 / 4.1、haiku 4）和不带版本号的名字落到仍在服务的同家族模型，
///   见 `model_id::RETIRED_GENERATIONS`。
/// - 其他模型按下方关键词规则映射，未命中的剥离 `-thinking` 后透传。
pub fn map_model(model: &str) -> Option<String> {
    if let Some(claude) = ClaudeModel::parse(model) {
        return Some(claude.upstream_id());
    }

    let model_lower = model.to_lowercase();

    if model_lower == "auto" {
        Some("auto".to_string())
    } else if model_lower.contains("deepseek") {
        Some("deepseek-3.2".to_string())
    } else if model_lower.contains("glm") {
        Some("glm-5".to_string())
    } else if model_lower.contains("minimax") {
        if model_lower.contains("2.5") || model_lower.contains("2-5") {
            Some("minimax-m2.5".to_string())
        } else {
            Some("minimax-m2.1".to_string())
        }
    } else if model_lower.contains("qwen") {
        Some("qwen3-coder-next".to_string())
    } else if model_lower.contains("kimi") {
        // kimi-k3（上游 2026-10-16 新增）；-thinking 后缀与别名同样归一到该 ID
        Some("kimi-k3".to_string())
    } else if model_lower.contains("gpt") {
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
    } else {
        // 未命中任何内置关键词规则：开放透传，可用性交由上游判断
        passthrough_model(model)
    }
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
