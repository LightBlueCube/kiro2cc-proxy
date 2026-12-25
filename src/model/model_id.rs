// Copyright (c) 2026 Harllan He. Licensed under MIT.
//! Claude 模型名解析：把客户端的各种写法解析为「家族 + 版本号」。
//!
//! 版本号按数字序列比较，不按子串匹配。新代际（如 5.6）不用改代码就能得到正确的规范 ID，
//! 也不会被较短版本（如 5）的判定吞掉。
//!
//! ```text
//! claude-sonnet-5-6            -> sonnet [5, 6] -> claude-sonnet-5.6
//! Claude Opus 5.5              -> opus   [5, 5] -> claude-opus-5.5
//! claude-opus-4-6[1m]          -> opus   [4, 6] -> claude-opus-4.6
//! claude-3-5-sonnet-20241022   -> sonnet [3, 5] -> claude-sonnet-4.5 (已退役代际)
//! ```

pub(crate) const FAMILY_SONNET: &str = "sonnet";
pub(crate) const FAMILY_OPUS: &str = "opus";
pub(crate) const FAMILY_HAIKU: &str = "haiku";
pub(crate) const FAMILY_FABLE: &str = "fable";

/// 不带 `claude` 前缀时也认作 Claude 的家族名（Claude Code 的 `sonnet` / `opus` 别名）
const BARE_FAMILIES: [&str; 3] = [FAMILY_SONNET, FAMILY_OPUS, FAMILY_HAIKU];

const CLAUDE_TOKEN: &str = "claude";
const THINKING_TOKEN: &str = "thinking";
const LATEST_TOKEN: &str = "latest";
const DATE_TOKEN_LEN: usize = 8;
const BRACKET_SUFFIX_START: char = '[';

/// 已退役代际 → 当前仍在服务的同家族模型。
///
/// 旧客户端仍会发这些名字，保持它们可用。表已冻结：新代际走规范 ID，不要往这里追加。
const RETIRED_GENERATIONS: &[(&str, &[u32], &str)] = &[
    (FAMILY_SONNET, &[], "claude-sonnet-4.5"),
    (FAMILY_SONNET, &[3], "claude-sonnet-4.5"),
    (FAMILY_SONNET, &[3, 5], "claude-sonnet-4.5"),
    (FAMILY_SONNET, &[3, 7], "claude-sonnet-4.5"),
    (FAMILY_OPUS, &[], "claude-opus-4.6"),
    (FAMILY_OPUS, &[3], "claude-opus-4.6"),
    (FAMILY_OPUS, &[4], "claude-opus-4.6"),
    (FAMILY_OPUS, &[4, 1], "claude-opus-4.6"),
    (FAMILY_HAIKU, &[], "claude-haiku-4.5"),
    (FAMILY_HAIKU, &[3], "claude-haiku-4.5"),
    (FAMILY_HAIKU, &[3, 5], "claude-haiku-4.5"),
    (FAMILY_HAIKU, &[4], "claude-haiku-4.5"),
];

/// 代际：`(major, minor)`，如 `claude-opus-4.7` 是 `(4, 7)`，`claude-opus-5` 是 `(5, 0)`
pub(crate) type Generation = (u32, u32);

/// 解析后的 Claude 模型：家族名加版本号数字序列（末尾的 0 已去掉，`5.0` 等同于 `5`）
#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) struct ClaudeModel {
    family: String,
    version: Vec<u32>,
}

impl ClaudeModel {
    /// 解析客户端模型名；不是 Claude 模型名（或写法无法识别）时返回 `None`
    pub(crate) fn parse(name: &str) -> Option<Self> {
        let lower = name.to_lowercase();
        let without_bracket_suffix = lower
            .split_once(BRACKET_SUFFIX_START)
            .map_or(lower.as_str(), |(head, _)| head);
        let (tokens, has_claude_prefix) = model_tokens(without_bracket_suffix);
        let (family, mut version) = split_family_and_version(&tokens)?;
        if !has_claude_prefix && !BARE_FAMILIES.contains(&family) {
            return None;
        }

        while version.last() == Some(&0) {
            version.pop();
        }
        Some(Self {
            family: family.to_string(),
            version,
        })
    }

    pub(crate) fn family(&self) -> &str {
        &self.family
    }

    /// 版本号恰好是 `(major, minor)`（`5` 视为 `5.0`）
    pub(crate) fn is_generation(&self, generation: Generation) -> bool {
        self.generation() == Some(generation)
    }

    /// 版本号不低于 `since`；没有版本号时为 false
    pub(crate) fn is_at_least(&self, since: Generation) -> bool {
        self.generation()
            .is_some_and(|generation| generation >= since)
    }

    /// 上游使用的规范 ID：`claude-{family}-{major}[.{minor}]`
    pub(crate) fn canonical_id(&self) -> String {
        if self.version.is_empty() {
            return format!("claude-{}", self.family);
        }
        let version: Vec<String> = self.version.iter().map(u32::to_string).collect();
        format!("claude-{}-{}", self.family, version.join("."))
    }

    /// 请求上游时使用的模型 ID：已退役代际落到仍在服务的模型，其余为规范 ID
    pub(crate) fn upstream_id(&self) -> String {
        RETIRED_GENERATIONS
            .iter()
            .find(|(family, version, _)| {
                *family == self.family && *version == self.version.as_slice()
            })
            .map_or_else(
                || self.canonical_id(),
                |(_, _, target)| (*target).to_string(),
            )
    }

    /// 没有版本号或超过两段时为 `None`
    fn generation(&self) -> Option<Generation> {
        match self.version.as_slice() {
            [major] => Some((*major, 0)),
            [major, minor] => Some((*major, *minor)),
            _ => None,
        }
    }
}

/// 切出模型名里有意义的词，返回它们以及名字里是否带 `claude` 前缀
///
/// `claude` 之前的词（如 Bedrock 的 `us.anthropic.`）丢弃；
/// thinking、latest、日期、上下文窗口标记（`1m`）、Bedrock 版本后缀（`-v1:0`）不属于模型名。
fn model_tokens(lower: &str) -> (Vec<&str>, bool) {
    let all_tokens: Vec<&str> = lower
        .split(|c: char| !c.is_ascii_alphanumeric())
        .filter(|token| !token.is_empty())
        .collect();
    let claude_position = all_tokens.iter().position(|token| *token == CLAUDE_TOKEN);
    let after_prefix = &all_tokens[claude_position.map_or(0, |position| position + 1)..];

    let tokens = after_prefix
        .iter()
        .copied()
        .take_while(|token| !is_bedrock_version_token(token))
        .filter(|token| !is_noise_token(token))
        .collect();
    (tokens, claude_position.is_some())
}

/// 把词序列分成唯一的家族名和按出现顺序排列的版本号；出现第二个字母词或混合词时返回 `None`
fn split_family_and_version<'a>(tokens: &[&'a str]) -> Option<(&'a str, Vec<u32>)> {
    let mut family = None;
    let mut version = Vec::new();
    for token in tokens {
        if token.bytes().all(|b| b.is_ascii_digit()) {
            version.push(token.parse::<u32>().ok()?);
        } else if token.bytes().all(|b| b.is_ascii_alphabetic()) {
            if family.replace(*token).is_some() {
                return None;
            }
        } else {
            return None;
        }
    }
    Some((family?, version))
}

/// Bedrock 版本后缀的起点，如 `v1`（`-v1:0`）
fn is_bedrock_version_token(token: &str) -> bool {
    token
        .strip_prefix('v')
        .is_some_and(|rest| !rest.is_empty() && rest.bytes().all(|b| b.is_ascii_digit()))
}

fn is_noise_token(token: &str) -> bool {
    token == THINKING_TOKEN
        || token == LATEST_TOKEN
        || is_date_token(token)
        || is_context_window_token(token)
}

/// 发布日期，如 `20250929`
fn is_date_token(token: &str) -> bool {
    token.len() == DATE_TOKEN_LEN && token.bytes().all(|b| b.is_ascii_digit())
}

/// 上下文窗口标记，如 `1m`、`200k`
fn is_context_window_token(token: &str) -> bool {
    let Some(digits) = token.strip_suffix(['k', 'm']) else {
        return false;
    };
    !digits.is_empty() && digits.bytes().all(|b| b.is_ascii_digit())
}

#[cfg(test)]
mod tests {
    use super::*;

    fn canonical(name: &str) -> Option<String> {
        ClaudeModel::parse(name).map(|m| m.canonical_id())
    }

    fn upstream(name: &str) -> Option<String> {
        ClaudeModel::parse(name).map(|m| m.upstream_id())
    }

    #[test]
    fn new_generation_gets_canonical_id_without_code_change() {
        assert_eq!(
            canonical("claude-sonnet-5-6").as_deref(),
            Some("claude-sonnet-5.6")
        );
        assert_eq!(
            canonical("claude-sonnet-5.6").as_deref(),
            Some("claude-sonnet-5.6")
        );
        assert_eq!(canonical("claude-opus-6").as_deref(), Some("claude-opus-6"));
        assert_eq!(
            canonical("claude-haiku-5-6-20270101").as_deref(),
            Some("claude-haiku-5.6")
        );
    }

    #[test]
    fn shorter_version_does_not_swallow_longer_version() {
        assert_eq!(
            canonical("claude-sonnet-5").as_deref(),
            Some("claude-sonnet-5")
        );
        assert_eq!(
            canonical("claude-sonnet-5-20260101").as_deref(),
            Some("claude-sonnet-5")
        );
        assert_eq!(
            canonical("claude-sonnet-50").as_deref(),
            Some("claude-sonnet-50")
        );
        assert_eq!(
            canonical("claude-haiku-5.0").as_deref(),
            Some("claude-haiku-5")
        );
    }

    #[test]
    fn separators_case_and_suffixes_are_normalized() {
        for name in [
            "claude-opus-4-6",
            "claude-opus-4.6",
            "Claude Opus 4.6",
            "claude-opus.4.6",
            "claude-opus-4-6-thinking",
            "claude-opus-4-6-20260101-thinking",
            "claude-opus-4-6[1m]",
            "claude-opus-4-6-1m",
            "claude-opus-4-6-latest",
            "us.anthropic.claude-opus-4-6-v1:0",
        ] {
            assert_eq!(
                canonical(name).as_deref(),
                Some("claude-opus-4.6"),
                "{name}"
            );
        }
    }

    #[test]
    fn old_naming_with_version_before_family_is_parsed() {
        let model = ClaudeModel::parse("claude-3-5-sonnet-20241022").unwrap();
        assert_eq!(model.family(), FAMILY_SONNET);
        assert!(model.is_generation((3, 5)));
        assert_eq!(
            canonical("claude-3-opus-20240229").as_deref(),
            Some("claude-opus-3")
        );
    }

    #[test]
    fn bare_classic_family_names_are_accepted() {
        assert_eq!(upstream("sonnet").as_deref(), Some("claude-sonnet-4.5"));
        assert_eq!(upstream("opus-4-6").as_deref(), Some("claude-opus-4.6"));
        assert_eq!(upstream("Haiku").as_deref(), Some("claude-haiku-4.5"));
    }

    #[test]
    fn non_claude_names_are_not_parsed() {
        for name in [
            "",
            "auto",
            "gpt-5.6-sol",
            "deepseek-3.2",
            "glm-5",
            "kimi-k3",
            "minimax-m2.5",
            "some-brand-new-model",
            "mysonnetproxy",
            "my-sonnet-proxy",
            "claude",
            "claude-sonnet-4-5-preview",
            "claude-sonnet-4o",
        ] {
            assert!(ClaudeModel::parse(name).is_none(), "{name}");
        }
    }

    #[test]
    fn unknown_family_with_claude_prefix_is_still_parsed() {
        assert_eq!(
            upstream("claude-fable-5-thinking").as_deref(),
            Some("claude-fable-5")
        );
        assert_eq!(
            upstream("claude-aurora-7-1").as_deref(),
            Some("claude-aurora-7.1")
        );
    }

    #[test]
    fn retired_generations_fall_to_current_model_of_same_family() {
        assert_eq!(
            upstream("claude-3-5-sonnet-20241022").as_deref(),
            Some("claude-sonnet-4.5")
        );
        assert_eq!(
            upstream("claude-3-7-sonnet-latest").as_deref(),
            Some("claude-sonnet-4.5")
        );
        assert_eq!(
            upstream("claude-opus-4-20250514").as_deref(),
            Some("claude-opus-4.6")
        );
        assert_eq!(
            upstream("claude-opus-4-1-20250805").as_deref(),
            Some("claude-opus-4.6")
        );
        assert_eq!(
            upstream("claude-haiku-4-20250514").as_deref(),
            Some("claude-haiku-4.5")
        );
    }

    #[test]
    fn serving_generations_are_not_remapped() {
        assert_eq!(
            upstream("claude-sonnet-4").as_deref(),
            Some("claude-sonnet-4")
        );
        assert_eq!(
            upstream("claude-sonnet-4-5-20250929").as_deref(),
            Some("claude-sonnet-4.5")
        );
        assert_eq!(
            upstream("claude-opus-5-5").as_deref(),
            Some("claude-opus-5.5")
        );
    }

    #[test]
    fn generation_comparisons_use_numeric_order() {
        let opus_4_6 = ClaudeModel::parse("claude-opus-4-6").unwrap();
        let opus_4_10 = ClaudeModel::parse("claude-opus-4-10").unwrap();
        let opus_5 = ClaudeModel::parse("claude-opus-5").unwrap();
        let opus_unversioned = ClaudeModel::parse("claude-opus").unwrap();

        assert!(opus_4_6.is_at_least((4, 6)));
        assert!(!opus_4_6.is_at_least((4, 7)));
        assert!(opus_4_10.is_at_least((4, 7)));
        assert!(opus_5.is_at_least((4, 7)));
        assert!(opus_5.is_generation((5, 0)));
        assert!(!opus_unversioned.is_at_least((0, 0)));
    }
}
