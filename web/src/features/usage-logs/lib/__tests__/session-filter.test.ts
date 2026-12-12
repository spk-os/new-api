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

import { buildSearchParams } from '../filter'
import { buildQueryParams } from '../query-params'
import { buildApiParams } from '../utils'

describe('session filter parameter', () => {
  test('buildSearchParams passes the raw session input through for common logs', () => {
    const params = buildSearchParams(
      { startTime: new Date(0), endTime: new Date(0), session: 'refactor' },
      'common'
    )

    expect(params.session).toBe('refactor')
  })

  test('buildSearchParams omits session when the filter is empty', () => {
    const params = buildSearchParams(
      { startTime: new Date(0), endTime: new Date(0), session: '' },
      'common'
    )

    expect(params).not.toHaveProperty('session')
  })

  test('buildApiParams maps the session search param without adding wildcards or escaping', () => {
    const params = buildApiParams({
      page: 1,
      pageSize: 100,
      searchParams: { session: 'hello world%' },
      isAdmin: false,
    })

    expect(params.session).toBe('hello world%')
  })

  test('buildApiParams keeps an empty session out of the API request', () => {
    const params = buildApiParams({
      page: 1,
      pageSize: 100,
      searchParams: { session: '' },
      isAdmin: false,
    })

    expect(params).not.toHaveProperty('session')
  })

  test('buildQueryParams drops an empty session value instead of sending it', () => {
    const query = buildQueryParams({ session: '', client: 'cc' })

    expect(query.get('session')).toBeNull()
    expect(query.get('client')).toBe('cc')
  })
})
