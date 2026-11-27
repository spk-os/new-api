/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/
import { useQuery } from '@tanstack/react-query'
import { useEffect, useMemo, useState } from 'react'
import { useTranslation } from 'react-i18next'

import {
  Select,
  SelectContent,
  SelectGroup,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select'
import { getChannelQuotaDates } from '@/features/dashboard/api'
import { ModelTokenChart } from '@/features/dashboard/components/models/model-token-chart'
import { getDefaultDays } from '@/features/dashboard/lib'
import type {
  ChannelQuotaDataItem,
  DashboardFilters,
  QuotaDataItem,
} from '@/features/dashboard/types'
import { ROLE } from '@/lib/roles'
import { computeTimeRange } from '@/lib/time'
import { useAuthStore } from '@/stores/auth-store'

interface ModelTokenRankingSectionProps {
  data: QuotaDataItem[]
  loading?: boolean
  filters?: DashboardFilters
  timeGranularity?: DashboardFilters['time_granularity']
}

const ALL_CHANNELS_VALUE = 'all'

// Map model-level rows from /api/data/channels?channel_id=x onto the chart
// shape so the ranking bar/tooltip/stacking logic is reused verbatim.
function toQuotaDataItems(rows: ChannelQuotaDataItem[]): QuotaDataItem[] {
  return rows.map((row) => ({
    model_name: row.model_name,
    created_at: row.created_at,
    token_used: row.token_used,
    count: row.count,
    quota: row.quota,
    prompt_tokens: row.prompt_tokens,
    completion_tokens: row.completion_tokens,
    cache_tokens: row.cache_tokens,
  }))
}

// Token 用量排名 + 管理员专属的渠道过滤下拉：默认显示全部（沿用
// /api/data 的全模型口径），下拉只列出当前时间范围内有使用记录的渠道，
// 选中渠道后改为该渠道的模型用量统计
// （/api/data/channels?channel_id=x，AdminAuth）。
export function ModelTokenRankingSection(props: ModelTokenRankingSectionProps) {
  const { t } = useTranslation()
  const userRole = useAuthStore((state) => state.auth.user?.role)
  const isAdmin = Boolean(userRole && userRole >= ROLE.ADMIN)
  const [selectedChannel, setSelectedChannel] =
    useState<string>(ALL_CHANNELS_VALUE)
  const [channelData, setChannelData] = useState<QuotaDataItem[]>([])
  const [channelLoading, setChannelLoading] = useState(false)

  const timeRange = useMemo(
    () =>
      computeTimeRange(
        getDefaultDays(props.filters?.time_granularity),
        props.filters?.start_timestamp,
        props.filters?.end_timestamp
      ),
    [props.filters]
  )
  const { start_timestamp: rangeStart, end_timestamp: rangeEnd } = timeRange

  // 渠道维度聚合行同时给出「当前时间范围内有使用记录的渠道」及其名称，
  // 因此不再拉取全量渠道列表，避免把没有用量、选了也没意义的渠道列进下拉。
  const { data: channelUsage } = useQuery({
    queryKey: ['dashboard', 'channel-usage', rangeStart, rangeEnd],
    queryFn: () => getChannelQuotaDates(timeRange),
    enabled: isAdmin,
    staleTime: 5 * 60 * 1000,
    placeholderData: (previousData) => previousData,
  })

  const channelItems = useMemo(() => {
    const nameById = new Map<number, string>()
    for (const row of channelUsage?.data ?? []) {
      const channelId = row.channel_id ?? 0
      // channel_id=0 是未记录渠道的历史行，不对应任何可选渠道
      if (channelId <= 0 || nameById.has(channelId)) continue
      nameById.set(
        channelId,
        row.channel_name?.trim() || `channel-${channelId}`
      )
    }
    const usedChannels = [...nameById.entries()]
      .sort(([a], [b]) => a - b)
      .map(([id, name]) => ({
        value: String(id),
        label: `${name} (#${id})`,
      }))
    return [
      { value: ALL_CHANNELS_VALUE, label: t('All Channels') },
      ...usedChannels,
    ]
  }, [channelUsage?.data, t])

  // 切换时间范围后选中渠道可能不再有使用记录，此时回落到「全部渠道」
  const activeChannelValue = channelItems.some(
    (item) => item.value === selectedChannel
  )
    ? selectedChannel
    : ALL_CHANNELS_VALUE
  const channelLabel =
    channelItems.find((item) => item.value === activeChannelValue)?.label ??
    t('All Channels')

  const isChannelFiltered = activeChannelValue !== ALL_CHANNELS_VALUE

  // 选中渠道后拉取该渠道的按模型聚合数据，与页面时间范围保持一致
  useEffect(() => {
    if (!isAdmin || !isChannelFiltered) {
      setChannelData([])
      setChannelLoading(false)
      return
    }
    const abortController = new AbortController()
    setChannelLoading(true)

    void getChannelQuotaDates({
      ...timeRange,
      channel_id: Number(activeChannelValue),
    })
      .then((res) => {
        if (abortController.signal.aborted) return
        setChannelData(toQuotaDataItems(res?.data || []))
      })
      .catch(() => {
        if (abortController.signal.aborted) return
        setChannelData([])
      })
      .finally(() => {
        if (!abortController.signal.aborted) setChannelLoading(false)
      })

    return () => {
      abortController.abort()
    }
  }, [isAdmin, isChannelFiltered, activeChannelValue, timeRange])

  const channelSelect = isAdmin ? (
    <Select
      items={channelItems}
      value={activeChannelValue}
      onValueChange={(value) => {
        const next = typeof value === 'string' ? value : ALL_CHANNELS_VALUE
        if (next === ALL_CHANNELS_VALUE) {
          setChannelData([])
          setChannelLoading(false)
        }
        setSelectedChannel(next)
      }}
    >
      <SelectTrigger
        size='sm'
        className='bg-background text-muted-foreground h-7 max-w-[220px] gap-1 text-xs'
        aria-label={t('All Channels')}
      >
        <SelectValue>{channelLabel}</SelectValue>
      </SelectTrigger>
      <SelectContent alignItemWithTrigger={false}>
        <SelectGroup>
          {channelItems.map((item) => (
            <SelectItem key={item.value} value={item.value}>
              {item.label}
            </SelectItem>
          ))}
        </SelectGroup>
      </SelectContent>
    </Select>
  ) : null

  return (
    <ModelTokenChart
      data={isChannelFiltered ? channelData : props.data}
      loading={isChannelFiltered ? channelLoading : props.loading}
      timeGranularity={props.timeGranularity}
      headerActions={channelSelect}
    />
  )
}
