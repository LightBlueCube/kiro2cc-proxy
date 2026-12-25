// Copyright (c) 2026 Harllan He. Licensed under MIT.
//! 上游当前提供的模型 ID（取自账号模型目录），供模型名解析使用。
//!
//! 模型名解析是同步函数，调用处很多，不方便逐层传入目录。这里放一份进程级快照：
//! 目录刷新后发布，解析时读取。解析逻辑本身接收显式的 `LiveModels`，测试不依赖全局状态。

use std::cmp::Ordering;
use std::sync::{Arc, LazyLock};

use parking_lot::RwLock;

/// 上游当前提供的模型 ID
#[derive(Debug, Clone, Default)]
pub(crate) struct LiveModels {
    ids: Vec<String>,
}

impl LiveModels {
    pub(crate) fn new(ids: Vec<String>) -> Self {
        Self { ids }
    }

    /// 与 `name` 忽略大小写相等的模型 ID
    pub(crate) fn find_exact(&self, name: &str) -> Option<&str> {
        self.ids
            .iter()
            .find(|id| id.eq_ignore_ascii_case(name))
            .map(String::as_str)
    }

    /// 是否有以 `family` 开头的模型 ID（家族名是 ID 开头的字母部分，如 `glm-5` 的 `glm`）
    pub(crate) fn has_family(&self, family: &str) -> bool {
        !family.is_empty() && self.in_family(family).next().is_some()
    }

    /// 同家族里版本号最大的模型；版本号相同时取更短的 ID
    ///
    /// 版本号取 ID 中所有数字段，按顺序比较（`glm-5` 大于 `glm-4.7`）。
    /// 更短的 ID 优先，是为了让 `glm-5` 排在 `glm-5-air` 之前。
    pub(crate) fn newest_in_family(&self, family: &str) -> Option<&str> {
        self.in_family(family)
            .max_by(|a, b| compare_versions(a, b))
            .map(String::as_str)
    }

    fn in_family<'a>(&'a self, family: &str) -> impl Iterator<Item = &'a String> {
        self.ids
            .iter()
            .filter(move |id| leading_alpha_run(id).eq_ignore_ascii_case(family))
    }
}

/// 文本开头连续的字母部分，如 `glm-5` → `glm`、`qwen3-coder` → `qwen`
pub(crate) fn leading_alpha_run(text: &str) -> &str {
    let end = text
        .find(|c: char| !c.is_ascii_alphabetic())
        .unwrap_or(text.len());
    &text[..end]
}

fn version_numbers(id: &str) -> Vec<u64> {
    id.split(|c: char| !c.is_ascii_digit())
        .filter_map(|run| run.parse().ok())
        .collect()
}

fn compare_versions(a: &str, b: &str) -> Ordering {
    version_numbers(a)
        .cmp(&version_numbers(b))
        .then_with(|| b.len().cmp(&a.len()))
        .then_with(|| a.cmp(b))
}

static CURRENT: LazyLock<RwLock<Arc<LiveModels>>> =
    LazyLock::new(|| RwLock::new(Arc::new(LiveModels::default())));

/// 发布最新的上游模型 ID
pub(crate) fn publish(models: LiveModels) {
    *CURRENT.write() = Arc::new(models);
}

/// 最近一次发布的上游模型 ID；从未发布过时为空
pub(crate) fn current() -> Arc<LiveModels> {
    CURRENT.read().clone()
}

#[cfg(test)]
mod tests {
    use super::*;

    fn live(ids: &[&str]) -> LiveModels {
        LiveModels::new(ids.iter().map(|id| id.to_string()).collect())
    }

    #[test]
    fn find_exact_ignores_case() {
        let models = live(&["kimi-k3", "glm-5"]);
        assert_eq!(models.find_exact("KIMI-K3"), Some("kimi-k3"));
        assert_eq!(models.find_exact("kimi"), None);
    }

    #[test]
    fn family_is_leading_alphabetic_part_of_id() {
        let models = live(&["qwen3-coder-next", "glm-5"]);
        assert!(models.has_family("qwen"));
        assert!(models.has_family("glm"));
        assert!(!models.has_family("gl"));
        assert!(!models.has_family(""));
    }

    #[test]
    fn newest_in_family_compares_version_numbers_numerically() {
        let models = live(&["glm-4.7", "glm-5", "glm-10", "glm-9"]);
        assert_eq!(models.newest_in_family("glm"), Some("glm-10"));

        let minimax = live(&["minimax-m2.1", "minimax-m2.5"]);
        assert_eq!(minimax.newest_in_family("minimax"), Some("minimax-m2.5"));
    }

    #[test]
    fn newest_in_family_prefers_base_model_over_suffixed_variant() {
        let models = live(&["glm-5-air", "glm-5", "glm-5-flash"]);
        assert_eq!(models.newest_in_family("glm"), Some("glm-5"));
    }

    #[test]
    fn newest_in_family_ignores_other_families() {
        let models = live(&["glm-5", "kimi-k3"]);
        assert_eq!(models.newest_in_family("kimi"), Some("kimi-k3"));
        assert_eq!(models.newest_in_family("deepseek"), None);
    }

    #[test]
    fn leading_alpha_run_stops_at_first_non_letter() {
        assert_eq!(leading_alpha_run("glm-5"), "glm");
        assert_eq!(leading_alpha_run("qwen3-coder"), "qwen");
        assert_eq!(leading_alpha_run("3.2"), "");
        assert_eq!(leading_alpha_run("auto"), "auto");
    }
}
