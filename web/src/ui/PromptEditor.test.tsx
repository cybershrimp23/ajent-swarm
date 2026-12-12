import { act, createEvent, fireEvent, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { useState } from 'react'
import { afterEach, describe, expect, it, vi } from 'vitest'

import { PromptEditor } from './PromptEditor'
import type { PromptRecall, PromptSource } from './PromptEditor'

type Suggestion = { path: string; dir?: boolean }

// fetchFor answers the two prompt lookups from tables keyed by query, so
// completion and recall tests can vary the wire per token state.
function fetchFor(files: Record<string, Suggestion[]>, recall: string[] = []) {
  return vi.fn(async (url: string | URL) => {
    const parsed = new URL(String(url), 'http://localhost')
    const query = parsed.searchParams.get('query') ?? ''
    if (parsed.pathname === '/api/files' || parsed.pathname.endsWith('/files')) {
      return Response.json({ items: files[query] ?? [] })
    }
    if (parsed.pathname === '/api/recall-lines' || parsed.pathname.endsWith('/recall-lines')) {
      return Response.json({
        items: recall.map((text, i) => ({ id: i + 1, text, createdAt: '2026-01-02T00:00:00Z' })),
      })
    }
    throw new Error(`unexpected fetch ${parsed.pathname}`)
  })
}

// Harness mirrors the controlled host: the draft lives in the test's state and
// every editor change writes back through it.
function Harness({
  source,
  recall,
  onEnter,
}: {
  source?: PromptSource
  recall?: PromptRecall
  onEnter?: (draft: string) => void
}) {
  const [value, setValue] = useState('')
  return (
    <PromptEditor
      value={value}
      onChange={setValue}
      source={source}
      recall={recall}
      onEnter={onEnter}
      aria-label="Prompt"
    />
  )
}

const workspace: PromptSource = { kind: 'workspace', workspace: '/repo' }

// deferredFiles holds every /files reply until the test releases it, so a late
// completion can land after the search closed regardless of timers; recall
// lookups answer at once so Ctrl+R opens normally.
function deferredFiles() {
  const pending = new Map<string, (res: Response) => void>()
  let calls = 0
  const fetchSpy = vi.fn((url: string | URL) => {
    const parsed = new URL(String(url), 'http://localhost')
    if (!parsed.pathname.endsWith('/files')) return Promise.resolve(Response.json({ items: [] }))
    calls++
    return new Promise<Response>((resolve) => {
      pending.set(parsed.searchParams.get('query') ?? '', resolve)
    })
  })
  return {
    fetchSpy,
    fired: (query: string) => pending.has(query),
    calls: () => calls,
    reply: (query: string, items: Suggestion[]) => pending.get(query)!(Response.json({ items })),
  }
}

// flushReply drains a resolved reply's promise chain inside act, so the late
// rows reach the component's state before the next assertion.
function flushReply() {
  return act(async () => {})
}

describe('PromptEditor', () => {
  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it('completes_workspace_at_paths', async () => {
    const user = userEvent.setup()
    const fetchSpy = fetchFor({ ma: [{ path: 'main.go' }] })
    vi.stubGlobal('fetch', fetchSpy)
    render(<Harness source={workspace} />)

    await user.type(screen.getByRole('textbox', { name: 'Prompt' }), 'look at @ma')
    await screen.findByRole('listbox', { name: 'Path suggestions' })
    await user.tab()

    expect(screen.getByRole('textbox', { name: 'Prompt' })).toHaveValue('look at @main.go ')
    const sent = new URL(String(fetchSpy.mock.calls[0]![0]), 'http://localhost')
    expect(sent.pathname).toBe('/api/files')
    expect(sent.searchParams.get('workspace')).toBe('/repo')
    expect(sent.searchParams.get('query')).toBe('ma')
  })

  it('completes_session_at_paths', async () => {
    const user = userEvent.setup()
    const fetchSpy = fetchFor({ ma: [{ path: 'session.go' }] })
    vi.stubGlobal('fetch', fetchSpy)
    render(<Harness source={{ kind: 'session', sessionId: '01S' }} />)

    await user.type(screen.getByRole('textbox', { name: 'Prompt' }), '@ma')
    await screen.findByRole('listbox', { name: 'Path suggestions' })
    await user.tab()

    expect(screen.getByRole('textbox', { name: 'Prompt' })).toHaveValue('@session.go ')
    expect(String(fetchSpy.mock.calls[0]![0])).toContain('/api/sessions/01S/files?query=ma')
  })

  it('slash_menu_tab_accepts', async () => {
    const user = userEvent.setup()
    render(<Harness />)
    await user.type(screen.getByRole('textbox', { name: 'Prompt' }), '/mo')
    await waitFor(() => expect(screen.getByRole('listbox', { name: 'Commands' })).toBeTruthy())
    await user.tab()
    expect(screen.getByRole('textbox', { name: 'Prompt' })).toHaveValue('/model ')
  })

  it('ctrl_j_inserts_a_newline', async () => {
    const user = userEvent.setup()
    render(<Harness />)
    const area = screen.getByRole('textbox', { name: 'Prompt' })
    await user.type(area, 'one two')
    await user.keyboard('{Control>}j{/Control}')
    expect(area).toHaveValue('one two\n')
  })

  it('ctrl_k_kill_yank_restores', async () => {
    const user = userEvent.setup()
    render(<Harness />)
    const area = screen.getByRole('textbox', { name: 'Prompt' })
    await user.type(area, 'hello world')
    await user.keyboard('{Home}')
    await user.keyboard('{Control>}k{/Control}')
    expect(area).toHaveValue('')

    await user.keyboard('{Control>}y{/Control}')
    expect(area).toHaveValue('hello world')
  })

  it('ctrl_r_workspace_recall', async () => {
    const user = userEvent.setup()
    const fetchSpy = fetchFor({}, ['older prompt', 'unrelated line'])
    vi.stubGlobal('fetch', fetchSpy)
    render(<Harness source={workspace} />)

    const area = screen.getByRole('textbox', { name: 'Prompt' })
    await user.click(area)
    await user.keyboard('{Control>}r{/Control}')
    await waitFor(() => expect(screen.getByLabelText('Prompt history search')).toBeTruthy())
    const sent = new URL(String(fetchSpy.mock.calls[0]![0]), 'http://localhost')
    expect(sent.pathname).toBe('/api/recall-lines')
    expect(sent.searchParams.get('workspace')).toBe('/repo')

    await user.type(area, 'older')
    await screen.findByRole('option', { name: /older prompt/ })
    await user.keyboard('{Enter}')
    expect(area).toHaveValue('older prompt')
  })

  it('enter_without_submit_keeps_newline', () => {
    render(<Harness />)
    const area = screen.getByRole('textbox', { name: 'Prompt' })
    const ev = createEvent.keyDown(area, { key: 'Enter' })
    fireEvent(area, ev)
    expect(ev.defaultPrevented).toBe(false)
  })

  it('enter_with_submit_claims_press', () => {
    const onEnter = vi.fn()
    render(<Harness onEnter={onEnter} />)
    const area = screen.getByRole('textbox', { name: 'Prompt' })
    const ev = createEvent.keyDown(area, { key: 'Enter' })
    fireEvent(area, ev)
    expect(ev.defaultPrevented).toBe(true)
    expect(onEnter).toHaveBeenCalledWith('')
  })

  it('unmoved_enter_with_menu_keeps_newline', async () => {
    const user = userEvent.setup()
    vi.stubGlobal('fetch', fetchFor({ ma: [{ path: 'main.go' }] }))
    render(<Harness source={workspace} />)
    const area = screen.getByRole('textbox', { name: 'Prompt' })
    await user.type(area, '@ma')
    await screen.findByRole('listbox', { name: 'Path suggestions' })

    const ev = createEvent.keyDown(area, { key: 'Enter' })
    fireEvent(area, ev)
    expect(ev.defaultPrevented).toBe(false)
  })

  it('source_less_plain_textarea', async () => {
    const user = userEvent.setup()
    const fetchSpy = vi.fn()
    vi.stubGlobal('fetch', fetchSpy)
    render(<Harness />)

    await user.type(screen.getByRole('textbox', { name: 'Prompt' }), '@ma')
    await user.keyboard('{Control>}r{/Control}')

    expect(screen.queryByLabelText('Prompt history search')).toBeNull()
    expect(fetchSpy).not.toHaveBeenCalled()
  })

  it('search_close_hides_late_reply', async () => {
    const user = userEvent.setup()
    const files = deferredFiles()
    vi.stubGlobal('fetch', files.fetchSpy)
    render(<Harness source={workspace} />)

    const area = screen.getByRole('textbox', { name: 'Prompt' })
    await user.type(area, 'see @ma')
    // the lookup is still on the wire when Ctrl+R opens with no menu visible
    await waitFor(() => expect(files.fired('ma')).toBe(true))
    await user.keyboard('{Control>}r{/Control}')
    expect(await screen.findByLabelText('Prompt history search')).toBeInTheDocument()
    await user.keyboard('{Escape}') // nothing matched, closes without an accept

    files.reply('ma', [{ path: 'src/main.go' }])
    await flushReply()
    // the late reply never reopens a menu over the untouched draft
    expect(screen.queryByRole('listbox', { name: 'Path suggestions' })).not.toBeInTheDocument()

    // and completion still answers the next edit normally
    const before = files.calls()
    await user.type(area, 'c')
    await waitFor(() => expect(files.calls()).toBeGreaterThan(before))
    files.reply('mac', [{ path: 'src/main.go' }])
    expect(await screen.findByRole('listbox', { name: 'Path suggestions' })).toBeInTheDocument()
  })

  it('landing_under_search_stays_hidden', async () => {
    const user = userEvent.setup()
    const files = deferredFiles()
    vi.stubGlobal('fetch', files.fetchSpy)
    render(<Harness source={workspace} />)

    const area = screen.getByRole('textbox', { name: 'Prompt' })
    await user.type(area, 'see @ma')
    await waitFor(() => expect(files.fired('ma')).toBe(true))
    await user.keyboard('{Control>}r{/Control}')
    expect(await screen.findByLabelText('Prompt history search')).toBeInTheDocument()

    files.reply('ma', [{ path: 'src/main.go' }])
    await flushReply()
    // the rows landed under the open search; closing it must not resurrect them
    await user.keyboard('{Escape}')
    expect(screen.queryByRole('listbox', { name: 'Path suggestions' })).not.toBeInTheDocument()

    // an explicit re-complete summons the menu again
    const before = files.calls()
    await user.tab()
    await waitFor(() => expect(files.calls()).toBeGreaterThan(before))
    files.reply('ma', [{ path: 'src/main.go' }])
    expect(await screen.findByRole('listbox', { name: 'Path suggestions' })).toBeInTheDocument()
  })

  it('open_menu_close_search_stays_hidden', async () => {
    const user = userEvent.setup()
    vi.stubGlobal('fetch', fetchFor({ ma: [{ path: 'src/main.go' }] }))
    render(<Harness source={workspace} />)

    const area = screen.getByRole('textbox', { name: 'Prompt' })
    await user.type(area, 'see @ma')
    expect(await screen.findByRole('listbox', { name: 'Path suggestions' })).toBeInTheDocument()
    // the search claims the field; closing it without an accept keeps the
    // visible menu hidden too
    await user.keyboard('{Control>}r{/Control}')
    expect(await screen.findByLabelText('Prompt history search')).toBeInTheDocument()
    await user.keyboard('{Escape}')
    expect(screen.queryByRole('listbox', { name: 'Path suggestions' })).not.toBeInTheDocument()
  })

  it('dismissal_survives_token_move', async () => {
    const user = userEvent.setup()
    vi.stubGlobal('fetch', fetchFor({ ma: [{ path: 'src/main.go' }] }))
    render(<Harness source={workspace} />)

    const area = screen.getByRole('textbox', { name: 'Prompt' })
    await user.type(area, 'look at @ma')
    expect(await screen.findByRole('listbox', { name: 'Path suggestions' })).toBeInTheDocument()
    await user.keyboard('{Escape}')
    expect(screen.queryByRole('listbox', { name: 'Path suggestions' })).not.toBeInTheDocument()

    // the same query at a new position stays hidden until the query changes,
    // the way an in-flight reply for it would
    fireEvent.change(area, { target: { value: '@ma' } })
    expect(screen.queryByRole('listbox', { name: 'Path suggestions' })).not.toBeInTheDocument()

    await user.tab()
    expect(await screen.findByRole('listbox', { name: 'Path suggestions' })).toBeInTheDocument()
  })
})
