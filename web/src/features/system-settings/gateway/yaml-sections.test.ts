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

import {
  applyTabEdit,
  joinYaml,
  splitYaml,
  tabDefs,
  tabText,
  upsertSection,
} from './yaml-sections'

const SAMPLE = `# top-level comment
# belongs to first key
llm_gateway:
  default:
    group: default
providers:
  zhipu:
    base_url: https://open.bigmodel.cn
cost:
  ali_glm-5.2:
    input: 0.5
alarm:
  one-req-tokens: 200000
model_name_mapping:
  - pattern: Sonnet*
    replacement: ali_glm-5.2
# trailing comment after last key
`

const NO_ALARM = `llm_gateway:
  default:
    group: default
providers:
  zhipu:
    base_url: https://open.bigmodel.cn
cost:
  ali_glm-5.2:
    input: 0.5
model_name_mapping:
  - pattern: Sonnet*
    replacement: ali_glm-5.2
`

describe('yaml-sections round-trip', () => {
  test('joinYaml(splitYaml(text)) === text for a full config', () => {
    expect(joinYaml(splitYaml(SAMPLE))).toBe(SAMPLE)
  })

  test('preserves comments, blank lines and indentation byte-for-byte', () => {
    const sections = splitYaml(SAMPLE)
    const llm = sections.find((s) => s.key === 'llm_gateway')
    expect(llm).toBeTruthy()
    expect(llm?.text.startsWith('# top-level comment')).toBe(true)
    expect(llm?.text.includes('llm_gateway:')).toBe(true)
    // leading comments attach to the first key, not dropped
    expect(sections[0].key).toBe('llm_gateway')
  })

  test('trailing comment after last key is preserved in last section', () => {
    const sections = splitYaml(SAMPLE)
    const last = sections.at(-1)
    expect(last?.key).toBe('model_name_mapping')
    expect(last?.text).toMatch(/# trailing comment after last key\n?$/)
    expect(joinYaml(sections)).toBe(SAMPLE)
  })

  test('empty input yields no sections and joins to empty', () => {
    expect(splitYaml('')).toEqual([])
    expect(joinYaml([])).toBe('')
  })

  test('round-trip identity for config missing some known keys', () => {
    expect(joinYaml(splitYaml(NO_ALARM))).toBe(NO_ALARM)
  })
})

describe('yaml-sections upsert', () => {
  test('inserts a missing known key at its canonical position', () => {
    const sections = splitYaml(NO_ALARM)
    const next = upsertSection(
      sections,
      'alarm',
      'alarm:\n  one-req-tokens: 200000\n'
    )
    const keys = next.map((s) => s.key)
    // alarm ranks after model_name_mapping/providers/cost in KNOWN_KEYS,
    // so it is appended at the end of the existing sections.
    expect(keys).toEqual([
      'llm_gateway',
      'providers',
      'cost',
      'model_name_mapping',
      'alarm',
    ])
    expect(next[4].key).toBe('alarm')
    expect(next[4].text).toBe('alarm:\n  one-req-tokens: 200000\n')
  })

  test('replaces text of an existing key without reordering', () => {
    const sections = splitYaml(SAMPLE)
    const next = upsertSection(
      sections,
      'cost',
      'cost:\n  ali_glm-5.2:\n    input: 1.0\n'
    )
    const cost = next.find((s) => s.key === 'cost')
    expect(cost?.text).toBe('cost:\n  ali_glm-5.2:\n    input: 1.0\n')
    expect(next.map((s) => s.key)).toEqual(sections.map((s) => s.key))
  })

  test('clearing a known key removes it; clearing an absent key is a no-op', () => {
    const sections = splitYaml(SAMPLE)
    const cleared = upsertSection(sections, 'alarm', '')
    expect(cleared.some((s) => s.key === 'alarm')).toBe(false)
    // absent key + empty text: no change
    const noop = upsertSection(splitYaml(NO_ALARM), 'alarm', '')
    expect(noop.map((s) => s.key)).toEqual(splitYaml(NO_ALARM).map((s) => s.key))
  })
})

describe('yaml-sections tabs', () => {
  // model_name_mapping follows llm_gateway in KNOWN_KEYS so its tab sits
  // right after "Routing & Groups".
  test('tabDefs lists all known keys always, plus Full at the end', () => {
    const tabs = tabDefs(splitYaml(NO_ALARM))
    expect(tabs.map((t) => t.value)).toEqual([
        'llm_gateway',
        'model_name_mapping',
        'providers',
        'cost',
        'alarm',
        '__full__',
      ])
  })

  test('tabDefs appends an Other tab when unknown top-level keys exist', () => {
    const withUnknown = `${NO_ALARM}custom_block:
  foo: bar
`
    const tabs = tabDefs(splitYaml(withUnknown))
    expect(tabs.map((t) => t.value)).toEqual([
        'llm_gateway',
        'model_name_mapping',
        'providers',
        'cost',
        'alarm',
        '__other__',
        '__full__',
      ])
  })

  test('tabText returns section text, empty string for absent key, joined for Full', () => {
    const sections = splitYaml(NO_ALARM)
    expect(tabText(sections, 'alarm')).toBe('')
    expect(tabText(sections, 'cost').startsWith('cost:')).toBeTruthy()
    expect(tabText(sections, '__full__')).toBe(joinYaml(sections))
  })

  test('Other tab text is the join of all unknown sections', () => {
    const text = `${NO_ALARM}custom_block:\n  foo: bar\n`
    const sections = splitYaml(text)
    expect(tabText(sections, '__other__')).toBe('custom_block:\n  foo: bar\n')
  })
})

describe('yaml-sections applyTabEdit', () => {
  test('editing a known tab upserts that key', () => {
    const sections = splitYaml(NO_ALARM)
    const next = applyTabEdit(
      sections,
      'alarm',
      'alarm:\n  one-req-tokens: 200000\n'
    )
    expect(next.find((s) => s.key === 'alarm')?.text).toBe(
      'alarm:\n  one-req-tokens: 200000\n'
    )
  })

  test('editing the Full tab re-splits the whole document', () => {
    const sections = splitYaml(SAMPLE)
    const fullText = tabText(sections, '__full__')
    // typing a char at the end: round-trip identity keeps value stable
    const appended = `${fullText}\n# note\n`
    const next = applyTabEdit(sections, '__full__', appended)
    expect(joinYaml(next)).toBe(appended)
  })

  test('editing the Other tab replaces unknown sections only', () => {
    const text = `${NO_ALARM}custom_block:\n  foo: bar\n`
    const sections = splitYaml(text)
    const next = applyTabEdit(sections, '__other__', 'extra:\n  k: 1\n')
    expect(next.map((s) => s.key)).toEqual([
      'llm_gateway',
      'providers',
      'cost',
      'model_name_mapping',
      'extra',
    ])
  })
})
