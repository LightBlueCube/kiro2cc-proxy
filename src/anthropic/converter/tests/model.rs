//! converter 测试（自 tests.rs 拆分，纯代码搬移）
#![cfg(test)]

use super::super::model::{map_model, map_model_with};
#[allow(unused_imports)]
use crate::anthropic::types::ContentBlock as _;
#[allow(unused_imports)]
use crate::kiro::model::requests::conversation::Message;
use crate::model::live_models::LiveModels;

#[test]
fn test_map_model_sonnet() {
    assert_eq!(map_model("claude-sonnet-4").unwrap(), "claude-sonnet-4");
    assert_eq!(
        map_model("claude-sonnet-4-20250514").unwrap(),
        "claude-sonnet-4"
    );
    assert_eq!(
        map_model("claude-sonnet-4-5-20250929").unwrap(),
        "claude-sonnet-4.5"
    );
    // claude-3-5-sonnet 含日期中有 "4"，但不含 sonnet-4，应兜底到 4.5
    assert_eq!(
        map_model("claude-3-5-sonnet-20241022").unwrap(),
        "claude-sonnet-4.5"
    );
}

#[test]
fn test_map_model_opus() {
    assert!(
        map_model("claude-opus-4-20250514")
            .unwrap()
            .contains("opus")
    );
}

#[test]
fn test_map_model_haiku() {
    assert!(
        map_model("claude-haiku-4-20250514")
            .unwrap()
            .contains("haiku")
    );
}

#[test]
fn test_map_model_haiku_5_5_aliases() {
    // haiku 5.5 映射（上游 ID 与 sonnet/opus 5.5 同为点号格式）
    assert_eq!(map_model("claude-haiku-5.5").unwrap(), "claude-haiku-5.5");
    assert_eq!(map_model("claude-haiku-5-5").unwrap(), "claude-haiku-5.5");
    assert_eq!(
        map_model("claude-haiku-5.5-thinking").unwrap(),
        "claude-haiku-5.5"
    );
    assert_eq!(
        map_model("claude-haiku-5-5-20261007").unwrap(),
        "claude-haiku-5.5"
    );
    assert_eq!(map_model("Claude Haiku 5.5").unwrap(), "claude-haiku-5.5");

    // 点号变体（与 opus.5 / sonnet.5 惯例一致，回归：谓词改写曾丢失点号写法）
    assert_eq!(map_model("claude-haiku.5.5").unwrap(), "claude-haiku-5.5");
    assert_eq!(map_model("claude-haiku.5-5").unwrap(), "claude-haiku-5.5");

    // 回归：4.x / 3.x haiku 不被 5.5 分支误命中
    assert_eq!(map_model("claude-haiku-4-5").unwrap(), "claude-haiku-4.5");
    assert_eq!(
        map_model("claude-haiku-4-20250514").unwrap(),
        "claude-haiku-4.5"
    );
    assert_eq!(
        map_model("claude-3-5-haiku-20241022").unwrap(),
        "claude-haiku-4.5"
    );

    // 非 5.5 的 haiku-5.x 保持自己的版本，不被改写成别的型号（上游没有时由上游报错）
    assert_eq!(map_model("claude-haiku-5.0").unwrap(), "claude-haiku-5");
    assert_eq!(map_model("claude-haiku-5.6").unwrap(), "claude-haiku-5.6");
    assert_eq!(map_model("claude-haiku-50").unwrap(), "claude-haiku-50");
}

#[test]
fn test_map_model_new_generation_is_not_downgraded() {
    // 回归：sonnet-5-6 曾因 `sonnet-5` 子串判定被降级成 claude-sonnet-5
    assert_eq!(map_model("claude-sonnet-5-6").unwrap(), "claude-sonnet-5.6");
    assert_eq!(map_model("claude-sonnet-5.6").unwrap(), "claude-sonnet-5.6");
    assert_eq!(
        map_model("claude-sonnet-5-6-thinking").unwrap(),
        "claude-sonnet-5.6"
    );
    assert_eq!(map_model("claude-opus-5-6").unwrap(), "claude-opus-5.6");
    assert_eq!(map_model("claude-opus-6").unwrap(), "claude-opus-6");
    assert_eq!(map_model("claude-sonnet-5").unwrap(), "claude-sonnet-5");
}

#[test]
fn test_map_model_accepts_claude_code_and_bedrock_spellings() {
    assert_eq!(map_model("claude-opus-4-6[1m]").unwrap(), "claude-opus-4.6");
    assert_eq!(
        map_model("us.anthropic.claude-sonnet-4-5-20250929-v1:0").unwrap(),
        "claude-sonnet-4.5"
    );
}

#[test]
fn test_map_model_passthrough_unknown() {
    // 开放透传：未命中内置规则的非空模型 ID 原样透传
    assert_eq!(map_model("gpt-4").unwrap(), "gpt-4");
    assert_eq!(
        map_model("some-brand-new-model").unwrap(),
        "some-brand-new-model"
    );
}

#[test]
fn test_map_model_passthrough_strips_thinking() {
    // 透传时剥离 -thinking 标记（thinking 由 req.thinking 单独控制）
    assert_eq!(map_model("gpt-4-thinking").unwrap(), "gpt-4");
    assert_eq!(
        map_model("brand-new-thinking-model").unwrap(),
        "brand-new-model"
    );
}

#[test]
fn test_map_model_empty_rejected() {
    // 空字符串仍拒绝
    assert!(map_model("").is_none());
    assert!(map_model("   ").is_none());
    assert!(map_model("-thinking").is_none());
}

#[test]
fn test_map_model_builtin_rules_unaffected() {
    // 内置规则优先级不变
    assert_eq!(map_model("claude-sonnet-4-5").unwrap(), "claude-sonnet-4.5");
    assert_eq!(map_model("gpt-5.6-sol").unwrap(), "gpt-5.6-sol");
}

#[test]
fn test_map_model_gpt_5_6_variants() {
    assert_eq!(map_model("gpt-5.6-sol").unwrap(), "gpt-5.6-sol");
    assert_eq!(map_model("gpt-5.6-terra").unwrap(), "gpt-5.6-terra");
    assert_eq!(map_model("gpt-5.6-luna").unwrap(), "gpt-5.6-luna");
    assert_eq!(map_model("gpt-5.6").unwrap(), "gpt-5.6-sol");
}

fn live(ids: &[&str]) -> LiveModels {
    LiveModels::new(ids.iter().map(|id| id.to_string()).collect())
}

fn third_party_catalog() -> LiveModels {
    live(&[
        "auto",
        "claude-sonnet-5.5",
        "deepseek-3.2",
        "glm-4.7",
        "glm-5",
        "kimi-k3",
        "minimax-m2.1",
        "minimax-m2.5",
        "qwen3-coder-next",
    ])
}

#[test]
fn test_map_model_kimi_k3() {
    // kimi-k3（上游 2026-10-16 新增）：含 -thinking 后缀与空格别名均归一到 kimi-k3
    let catalog = third_party_catalog();
    assert_eq!(map_model_with("kimi-k3", &catalog).unwrap(), "kimi-k3");
    assert_eq!(
        map_model_with("kimi-k3-thinking", &catalog).unwrap(),
        "kimi-k3"
    );
    assert_eq!(map_model_with("Kimi K3", &catalog).unwrap(), "kimi-k3");
}

#[test]
fn test_map_model_third_party_uses_live_catalog() {
    let catalog = third_party_catalog();
    for (requested, expected) in [
        // 名字与上游 ID 相同
        ("minimax-m2.1", "minimax-m2.1"),
        ("GLM-5-thinking", "glm-5"),
        // 没有同名上游 ID：取该家族在目录里最新的一个
        ("glm-4.6", "glm-5"),
        ("zai-org/glm-4.5", "glm-5"),
        ("deepseek-v3.2", "deepseek-3.2"),
        ("qwen3-coder", "qwen3-coder-next"),
        ("minimax", "minimax-m2.5"),
    ] {
        assert_eq!(
            map_model_with(requested, &catalog).as_deref(),
            Some(expected),
            "{requested}"
        );
    }
}

#[test]
fn test_map_model_new_third_party_model_needs_no_code_change() {
    // 上游新增 glm-6：旧名字自动指向它，不用改代码
    let mut ids = vec!["glm-5", "glm-6"];
    ids.push("kimi-k3");
    let catalog = live(&ids);
    assert_eq!(map_model_with("glm-4.6", &catalog).unwrap(), "glm-6");
}

#[test]
fn test_map_model_third_party_without_catalog_entry_is_passed_through() {
    let catalog = third_party_catalog();
    assert_eq!(
        map_model_with("mistral-large", &catalog).unwrap(),
        "mistral-large"
    );
    // 目录还没发布时同样透传，由上游判断
    assert_eq!(
        map_model_with("glm-4.6", &LiveModels::default()).unwrap(),
        "glm-4.6"
    );
}

#[test]
fn test_map_model_catalog_does_not_capture_unparsed_claude_or_gpt_names() {
    let catalog = third_party_catalog();
    // 无法识别的 claude 名字不能被目录里的 claude 模型吞掉
    assert_eq!(
        map_model_with("claude-sonnet-4-5-preview", &catalog).unwrap(),
        "claude-sonnet-4-5-preview"
    );
    assert_eq!(map_model_with("auto", &catalog).unwrap(), "auto");
    assert_eq!(map_model_with("gpt-5.6", &catalog).unwrap(), "gpt-5.6-sol");
}

#[test]
fn test_map_model_thinking_suffix_sonnet() {
    // thinking 后缀不应影响 sonnet 模型映射
    let result = map_model("claude-sonnet-4-5-20250929-thinking");
    assert_eq!(result, Some("claude-sonnet-4.5".to_string()));
}

#[test]
fn test_map_model_opus_5_aliases() {
    assert_eq!(map_model("claude-opus-5").unwrap(), "claude-opus-5");
    assert_eq!(
        map_model("claude-opus-5-thinking").unwrap(),
        "claude-opus-5"
    );
    assert_eq!(map_model("Claude Opus 5").unwrap(), "claude-opus-5");
    assert_eq!(
        map_model("claude-opus-5-20260101").unwrap(),
        "claude-opus-5"
    );
    assert_eq!(
        map_model("claude-opus-5-thinking-20260101").unwrap(),
        "claude-opus-5"
    );
    assert_eq!(map_model("claude-Opus-5").unwrap(), "claude-opus-5");

    // 回归：现有 opus-4.7/4.8 不被 opus-5 分支误命中
    assert_eq!(
        map_model("claude-opus-4-7-20251115").unwrap(),
        "claude-opus-4.7"
    );
    assert_eq!(map_model("claude-opus-4.8").unwrap(), "claude-opus-4.8");
    assert_eq!(map_model("claude-opus-4.6").unwrap(), "claude-opus-4.6");
    assert_eq!(map_model("claude-opus-4.5").unwrap(), "claude-opus-4.5");
    assert_eq!(map_model("claude-sonnet-5").unwrap(), "claude-sonnet-5");
}

#[test]
fn test_map_model_5_5_aliases() {
    // 5.5 代际映射（档位沿用 5 代）
    assert_eq!(map_model("claude-opus-5.5").unwrap(), "claude-opus-5.5");
    assert_eq!(map_model("claude-opus-5-5").unwrap(), "claude-opus-5.5");
    assert_eq!(
        map_model("claude-opus-5.5-thinking").unwrap(),
        "claude-opus-5.5"
    );
    assert_eq!(
        map_model("claude-opus-5.5-20260301").unwrap(),
        "claude-opus-5.5"
    );
    assert_eq!(map_model("Claude Opus 5.5").unwrap(), "claude-opus-5.5");
    assert_eq!(map_model("claude-sonnet-5.5").unwrap(), "claude-sonnet-5.5");
    assert_eq!(map_model("claude-sonnet-5-5").unwrap(), "claude-sonnet-5.5");
    assert_eq!(
        map_model("claude-sonnet-5.5-thinking").unwrap(),
        "claude-sonnet-5.5"
    );

    // 回归：现有 opus-5 / sonnet-5 不被 5.5 分支误命中
    assert_eq!(map_model("claude-opus-5").unwrap(), "claude-opus-5");
    assert_eq!(map_model("claude-sonnet-5").unwrap(), "claude-sonnet-5");
}

#[test]
fn test_map_model_thinking_suffix_opus_4_5() {
    // thinking 后缀不应影响 opus 4.5 模型映射
    let result = map_model("claude-opus-4-5-20251101-thinking");
    assert_eq!(result, Some("claude-opus-4.5".to_string()));
}

#[test]
fn test_map_model_thinking_suffix_opus_4_6() {
    // thinking 后缀不应影响 opus 4.6 模型映射
    let result = map_model("claude-opus-4-6-thinking");
    assert_eq!(result, Some("claude-opus-4.6".to_string()));
}

#[test]
fn test_map_model_thinking_suffix_haiku() {
    // thinking 后缀不应影响 haiku 模型映射
    let result = map_model("claude-haiku-4-5-20251001-thinking");
    assert_eq!(result, Some("claude-haiku-4.5".to_string()));
}

#[test]
fn test_map_model_fable_routes_to_kiro_fable() {
    assert_eq!(
        map_model("claude-fable-5"),
        Some("claude-fable-5".to_string())
    );
    assert_eq!(
        map_model("claude-fable-5-thinking"),
        Some("claude-fable-5".to_string())
    );
}

#[test]
fn test_map_model_opus_4_6_unchanged() {
    // 回归：opus-4-6 默认走 claude-opus-4.6
    assert_eq!(
        map_model("claude-opus-4-6"),
        Some("claude-opus-4.6".to_string())
    );
}
