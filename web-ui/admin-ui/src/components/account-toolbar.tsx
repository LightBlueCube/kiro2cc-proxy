// Copyright (c) 2026 Harllan He. Licensed under MIT.
import { useEffect, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'
import { SearchBox, Segmented, Toggle, Toolbar, UpdatedAgo, type SegmentedOption } from '@/components/toolbar'
import type { AccountStateGroup } from '@/lib/account-state'
import type { HammerModeState, SetHammerModeRequest } from '@/types/api'

const MIN_HAMMER_SWITCH_SECS = 1
const MAX_HAMMER_SWITCH_SECS = 600

/** 分段筛选口径：按 accountStateGroup 归组（与指标条 abnormalCount 同源） */
export type AccountStatusFilter = 'all' | AccountStateGroup

const SEGMENTS: { key: AccountStatusFilter; labelKey: string; pipClass?: string }[] = [
  { key: 'all', labelKey: 'credentials.filterAll' },
  { key: 'healthy', labelKey: 'credentials.filterHealthy', pipClass: 'bg-ok' },
  { key: 'abnormal', labelKey: 'credentials.filterAbnormal', pipClass: 'bg-warn' },
  { key: 'disabled', labelKey: 'credentials.filterDisabled', pipClass: 'bg-ink-3' },
  // 额度耗尽桶：与「已禁用」并列展示，避免跨月可恢复的账号被人工永久禁用桶吞掉
  { key: 'quota_exceeded', labelKey: 'credentials.filterQuotaExceeded', pipClass: 'bg-danger' },
  { key: 'pending', labelKey: 'credentials.filterPending', pipClass: 'bg-brand' },
]

export interface AccountToolbarProps {
  searchQuery: string
  onSearchChange: (value: string) => void
  statusFilter: AccountStatusFilter
  onStatusFilterChange: (value: AccountStatusFilter) => void
  /** 各分段计数（基于搜索过滤后的集合，由调用方按 deriveAccountState 计算） */
  counts: Record<AccountStatusFilter, number>
  /** TanStack Query 的 dataUpdatedAt；0 = 尚未取到数据，不渲染「更新于」 */
  dataUpdatedAt: number
  /** 选号是否无视账号冷却与降级（仅后端本次运行有效） */
  ignoreHealth: boolean
  onIgnoreHealthChange: (enabled: boolean) => void
  /** 强制灌号模式（仅后端本次运行有效） */
  hammerMode: HammerModeState
  onHammerModeChange: (req: SetHammerModeRequest) => void
}

/** 工具栏（设计稿 .toolbar）：搜索 + 状态分段筛选 + 无视冷却/强制灌号开关 + 更新时间 */
export function AccountToolbar({
  searchQuery,
  onSearchChange,
  statusFilter,
  onStatusFilterChange,
  counts,
  dataUpdatedAt,
  ignoreHealth,
  onIgnoreHealthChange,
  hammerMode,
  onHammerModeChange,
}: AccountToolbarProps) {
  const { t } = useTranslation()
  const [switchSecsDraft, setSwitchSecsDraft] = useState(String(hammerMode.switchAfterSecs))

  useEffect(() => {
    setSwitchSecsDraft(String(hammerMode.switchAfterSecs))
  }, [hammerMode.switchAfterSecs])

  const commitSwitchSecs = () => {
    const trimmed = switchSecsDraft.trim()
    const parsed = Number(trimmed)
    const isValid =
      trimmed !== '' &&
      Number.isInteger(parsed) &&
      parsed >= MIN_HAMMER_SWITCH_SECS &&
      parsed <= MAX_HAMMER_SWITCH_SECS
    if (!isValid) {
      setSwitchSecsDraft(String(hammerMode.switchAfterSecs))
      toast.error(t('credentials.toastHammerSwitchSecsInvalid'))
      return
    }
    if (parsed !== hammerMode.switchAfterSecs) {
      onHammerModeChange({ switchAfterSecs: parsed })
    }
  }

  const options: SegmentedOption<AccountStatusFilter>[] = SEGMENTS.map((seg) => ({
    key: seg.key,
    label: t(seg.labelKey),
    pipClass: seg.pipClass,
    count: counts[seg.key],
  }))

  return (
    <Toolbar>
      <SearchBox
        value={searchQuery}
        onChange={onSearchChange}
        placeholder={t('credentials.searchPlaceholder')}
        clearLabel={t('credentials.searchClear')}
      />
      <Segmented
        value={statusFilter}
        onChange={onStatusFilterChange}
        groupLabel={t('credentials.filterGroupLabel')}
        options={options}
      />
      {/* 开启后选号会持续请求冷却中的账号：开关周围换警示底色 */}
      <div
        title={t('credentials.ignoreHealthHint')}
        className={`flex h-[31px] shrink-0 items-center rounded-[7px] border px-2.5 transition-colors ${
          ignoreHealth ? 'border-warn-line bg-warn-soft text-warn' : 'border-transparent'
        }`}
      >
        <Toggle
          checked={ignoreHealth}
          onChange={onIgnoreHealthChange}
          label={t('credentials.ignoreHealth')}
          tone="warn"
        />
      </div>
      {/* 开启后单号 429 零延迟持续重试，超过设定秒数切下一账号：开关周围换警示底色 */}
      <div
        title={t('credentials.hammerModeHint')}
        className={`flex h-[31px] shrink-0 items-center gap-2 rounded-[7px] border px-2.5 transition-colors ${
          hammerMode.enabled ? 'border-warn-line bg-warn-soft text-warn' : 'border-transparent'
        }`}
      >
        <Toggle
          checked={hammerMode.enabled}
          onChange={(enabled) => onHammerModeChange({ enabled })}
          label={t('credentials.hammerMode')}
          tone="warn"
        />
        <label
          title={t('credentials.hammerSwitchSecsHint')}
          className="flex items-center gap-1 text-[11px] text-ink-2"
        >
          <input
            type="number"
            min={MIN_HAMMER_SWITCH_SECS}
            max={MAX_HAMMER_SWITCH_SECS}
            value={switchSecsDraft}
            onChange={(e) => setSwitchSecsDraft(e.target.value)}
            onBlur={commitSwitchSecs}
            onKeyDown={(e) => {
              if (e.key === 'Enter') {
                e.currentTarget.blur()
              }
            }}
            aria-label={t('credentials.hammerSwitchSecsLabel')}
            className="h-[22px] w-[46px] rounded-[5px] border border-hairline-2 bg-surface px-1.5 text-center font-mono text-[11px] tabular-nums text-ink outline-none focus:border-brand"
          />
          <span>{t('credentials.hammerSwitchSecsUnit')}</span>
        </label>
      </div>
      <UpdatedAgo dataUpdatedAt={dataUpdatedAt} />
    </Toolbar>
  )
}
