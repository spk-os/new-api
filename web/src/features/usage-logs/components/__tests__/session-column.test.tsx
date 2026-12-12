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
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import {
  flexRender,
  getCoreRowModel,
  useReactTable,
} from '@tanstack/react-table'
import { render, screen } from '@testing-library/react'
import { expect, it } from 'vitest'

import type { UsageLog } from '../../data/schema'
import { useCommonLogsColumns } from '../columns/common-logs-columns'

function makeLog(overrides: Partial<UsageLog> = {}): UsageLog {
  return {
    id: 1,
    user_id: 2,
    created_at: 1788840000,
    type: 2,
    content: '',
    username: 'alice',
    token_name: 'prod',
    model_name: 'gpt-4o-mini',
    quota: 1000,
    prompt_tokens: 10,
    completion_tokens: 5,
    use_time: 1,
    is_stream: false,
    channel: 1,
    channel_name: 'ch',
    token_id: 3,
    group: 'default',
    ip: '203.0.113.1',
    client: 'cc',
    other: '',
    request_id: 'req-1',
    upstream_request_id: '',
    session_id: '',
    session_title: '',
    ...overrides,
  }
}

function SessionCell(props: { log: UsageLog; admin?: boolean }) {
  const columns = useCommonLogsColumns(props.admin ?? true, false)
  const table = useReactTable({
    data: [props.log],
    columns,
    getCoreRowModel: getCoreRowModel(),
  })
  const cell = table
    .getRowModel()
    .rows[0].getAllCells()
    .find((item) => item.column.id === 'session_title')
  if (!cell) throw new Error('The log must have a session column')
  return <>{flexRender(cell.column.columnDef.cell, cell.getContext())}</>
}

function renderSessionCell(props: Parameters<typeof SessionCell>[0]) {
  return render(
    <QueryClientProvider
      client={
        new QueryClient({ defaultOptions: { queries: { retry: false } } })
      }
    >
      <SessionCell {...props} />
    </QueryClientProvider>
  )
}

it('renders the session title above the session id with full values on hover', () => {
  renderSessionCell({
    log: makeLog({
      session_title: 'Refactor billing helpers',
      session_id: 'sess-abc-123',
    }),
  })

  const title = screen.getByText('Refactor billing helpers')
  expect(title).toHaveAttribute('title', 'Refactor billing helpers')
  const id = screen.getByText('sess-abc-123')
  expect(id).toHaveAttribute('title', 'sess-abc-123')
  expect(id).toHaveClass('font-mono')
})

it('shows only the id when the session has no title', () => {
  const { container } = renderSessionCell({
    log: makeLog({ session_id: 'sess-abc-123' }),
  })

  expect(screen.getByText('sess-abc-123')).toBeVisible()
  // 标题为空时主行不渲染，容器里只剩 id 行。
  expect(container.querySelectorAll('span')).toHaveLength(1)
})

it('shows only the title when the session has no id', () => {
  const { container } = renderSessionCell({
    log: makeLog({ session_title: 'Refactor billing helpers' }),
  })

  expect(screen.getByText('Refactor billing helpers')).toBeVisible()
  // 没有 session id 时 id 行不渲染，容器里只剩标题行。
  expect(container.querySelectorAll('span')).toHaveLength(1)
})

it('renders nothing when both session fields are empty', () => {
  const { container } = renderSessionCell({ log: makeLog() })

  expect(container).toBeEmptyDOMElement()
})
