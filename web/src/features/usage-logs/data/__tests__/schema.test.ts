/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/
import { describe, expect, test } from 'vitest'

import { usageLogSchema } from '../schema'

describe('usageLogSchema session fields', () => {
  test('parses session_id and session_title from the log response', () => {
    const log = usageLogSchema.parse({
      id: 1,
      user_id: 2,
      created_at: 1788840000,
      type: 2,
      content: '',
      session_id: 'sess-abc-123',
      session_title: 'Refactor billing helpers',
    })

    expect(log.session_id).toBe('sess-abc-123')
    expect(log.session_title).toBe('Refactor billing helpers')
  })

  test('defaults both session fields to empty strings when absent', () => {
    const log = usageLogSchema.parse({
      id: 1,
      user_id: 2,
      created_at: 1788840000,
      type: 2,
      content: '',
    })

    expect(log.session_id).toBe('')
    expect(log.session_title).toBe('')
  })
})
