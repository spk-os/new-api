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
import { describe, expect, test } from 'vitest'

import en from '@/i18n/locales/en.json'
import zh from '@/i18n/locales/zh.json'

import {
  CHANNEL_PROVIDER_PRESENTATION,
  CHANNEL_TYPE_NEW_API,
  CHANNEL_TYPE_SGLANG,
  CHANNEL_TYPE_SUB2API,
  CHANNEL_TYPE_TASK_PLUGIN,
  CHANNEL_TYPE_VLLM,
  CHANNEL_TYPES,
  CHANNEL_TYPE_OPTIONS,
  CLAUDE_FIELD_PASSTHROUGH_TYPES,
  FIELD_PASSTHROUGH_TYPES,
  MODEL_FETCHABLE_TYPES,
  OPENAI_FIELD_PASSTHROUGH_TYPES,
  TYPE_TO_KEY_PROMPT,
  type ChannelProviderPresentation,
} from '../../constants'
import { getChannelTypeIcon } from '../channel-utils'

// SPK 定制渠道类型在合并上游时被重新编号（见 backend constant/channel.go）。
// 上游原编号为 59=Sub2API、60=New API、61=Task Plugin、62=vLLM、63=SGLang；
// 合并上游后若只改 CHANNEL_TYPES 而漏改其它以数字为键的映射表，就会出现
// 描述文案/图标/key 提示/能力开关全部错位且无任何报错的情况。
// 本测试把「编号事实」钉死，防止下一次上游同步再次静默错位。

const SPK_TYPE_NUMBERS: Record<number, string> = {
  59: 'OpenCode',
  60: 'DevEco Code',
  61: 'WorkBuddy',
  62: 'BuddyS',
  64: 'Sub2API',
  65: 'New API',
  66: 'Task Plugin',
  67: 'vLLM',
  68: 'SGLang',
}

const SYMBOL_CONSTANTS: [number, string][] = [
  [CHANNEL_TYPE_SUB2API, 'Sub2API'],
  [CHANNEL_TYPE_NEW_API, 'New API'],
  [CHANNEL_TYPE_TASK_PLUGIN, 'Task Plugin'],
  [CHANNEL_TYPE_VLLM, 'vLLM'],
  [CHANNEL_TYPE_SGLANG, 'SGLang'],
]

describe('channel type numbering (SPK fork)', () => {
  test('symbol constants point at the backend numbering', () => {
    expect(CHANNEL_TYPE_SUB2API).toBe(64)
    expect(CHANNEL_TYPE_NEW_API).toBe(65)
    expect(CHANNEL_TYPE_TASK_PLUGIN).toBe(66)
    expect(CHANNEL_TYPE_VLLM).toBe(67)
    expect(CHANNEL_TYPE_SGLANG).toBe(68)
  })

  test('symbol constants are distinct', () => {
    const values = [
      CHANNEL_TYPE_SUB2API,
      CHANNEL_TYPE_NEW_API,
      CHANNEL_TYPE_TASK_PLUGIN,
      CHANNEL_TYPE_VLLM,
      CHANNEL_TYPE_SGLANG,
    ]
    expect(new Set(values).size).toBe(values.length)
  })

  test('CHANNEL_TYPES labels match each SPK type number', () => {
    for (const [id, label] of Object.entries(SPK_TYPE_NUMBERS)) {
      expect(
        CHANNEL_TYPES[Number(id) as keyof typeof CHANNEL_TYPES],
        `type ${id} should be ${label}`
      ).toBe(label)
    }
  })

  test('symbol constant labels agree with CHANNEL_TYPES', () => {
    for (const [id, label] of SYMBOL_CONSTANTS) {
      expect(CHANNEL_TYPES[id as keyof typeof CHANNEL_TYPES]).toBe(label)
    }
  })

  test('stale upstream number 63 is not used anywhere', () => {
    expect(63 in CHANNEL_TYPES).toBe(false)
    expect(TYPE_TO_KEY_PROMPT[63]).toBeUndefined()
    expect(MODEL_FETCHABLE_TYPES.has(63)).toBe(false)
    expect(FIELD_PASSTHROUGH_TYPES.has(63)).toBe(false)
    expect(OPENAI_FIELD_PASSTHROUGH_TYPES.has(63)).toBe(false)
    expect(CLAUDE_FIELD_PASSTHROUGH_TYPES.has(63)).toBe(false)
    expect(CHANNEL_PROVIDER_PRESENTATION[63]).toBeUndefined()
  })

  test('presentation covers every selectable type except task plugin', () => {
    const expected = Object.keys(CHANNEL_TYPES)
      .map(Number)
      .filter((t) => t !== 0 && t !== CHANNEL_TYPE_TASK_PLUGIN)
      .sort((a, b) => a - b)
    const actual = Object.keys(CHANNEL_PROVIDER_PRESENTATION)
      .map(Number)
      .sort((a, b) => a - b)
    expect(actual).toEqual(expected)
  })

  test('every presentation description has en and zh translations', () => {
    // i18next 资源以 translation 命名空间包裹，键在 en.translation / zh.translation 下。
    const enDict = (en as { translation: Record<string, string> }).translation
    const zhDict = (zh as { translation: Record<string, string> }).translation
    for (const [type, presentation] of Object.entries(
      CHANNEL_PROVIDER_PRESENTATION
    ) as [string, ChannelProviderPresentation][]) {
      expect(
        enDict[presentation.descriptionKey],
        `en.json missing description for type ${type}: ${presentation.descriptionKey}`
      ).toBeTruthy()
      expect(
        zhDict[presentation.descriptionKey],
        `zh.json missing description for type ${type}: ${presentation.descriptionKey}`
      ).toBeTruthy()
      if (presentation.detailKey) {
        expect(enDict[presentation.detailKey]).toBeTruthy()
        expect(zhDict[presentation.detailKey]).toBeTruthy()
      }
      if (presentation.badge) {
        expect(enDict[presentation.badge.labelKey]).toBeTruthy()
        expect(zhDict[presentation.badge.labelKey]).toBeTruthy()
      }
    }
  })

  test('self-hosted key prompts live on the vLLM / SGLang constants', () => {
    expect(TYPE_TO_KEY_PROMPT[CHANNEL_TYPE_VLLM]).toMatch(/vLLM/)
    expect(TYPE_TO_KEY_PROMPT[CHANNEL_TYPE_SGLANG]).toMatch(/SGLang/)
  })

  test('model-fetch capability includes Sub2API and New API', () => {
    expect(MODEL_FETCHABLE_TYPES.has(CHANNEL_TYPE_SUB2API)).toBe(true)
    expect(MODEL_FETCHABLE_TYPES.has(CHANNEL_TYPE_NEW_API)).toBe(true)
    expect(MODEL_FETCHABLE_TYPES.has(CHANNEL_TYPE_VLLM)).toBe(true)
    expect(MODEL_FETCHABLE_TYPES.has(CHANNEL_TYPE_SGLANG)).toBe(true)
  })

  test('field passthrough sets follow the symbol constants', () => {
    for (const set of [
      FIELD_PASSTHROUGH_TYPES,
      OPENAI_FIELD_PASSTHROUGH_TYPES,
      CLAUDE_FIELD_PASSTHROUGH_TYPES,
    ]) {
      expect(set.has(CHANNEL_TYPE_SUB2API)).toBe(true)
      expect(set.has(CHANNEL_TYPE_NEW_API)).toBe(true)
      expect(set.has(CHANNEL_TYPE_VLLM)).toBe(true)
      expect(set.has(CHANNEL_TYPE_SGLANG)).toBe(true)
    }
  })

  test('icons do not fall back to the generic provider for SPK types', () => {
    expect(getChannelTypeIcon(59)).toBe('OpenCode')
    expect(getChannelTypeIcon(CHANNEL_TYPE_SUB2API)).toBe('Sub2API')
    expect(getChannelTypeIcon(CHANNEL_TYPE_NEW_API)).toBe('NewAPI')
    expect(getChannelTypeIcon(CHANNEL_TYPE_VLLM)).toBe('Vllm')
    expect(getChannelTypeIcon(CHANNEL_TYPE_SGLANG)).toBe('SGLang')
  })

  test('display order keeps every non-zero type exactly once', () => {
    const values = CHANNEL_TYPE_OPTIONS.map((option) => option.value)
    expect(new Set(values).size).toBe(values.length)
    const expected = Object.keys(CHANNEL_TYPES)
      .map(Number)
      .filter((t) => t !== 0)
      .sort((a, b) => a - b)
    expect([...values].sort((a, b) => a - b)).toEqual(expected)
  })
})
