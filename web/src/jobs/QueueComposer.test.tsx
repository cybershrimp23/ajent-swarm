import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import { QueueComposer } from './QueueComposer'
import type { Job } from '../api/types'

// The composer is provider-free: it only talks to POST /api/jobs/queue. The
// launch facts arrive as props (QueueWithFacts loads them), so their endpoints
// stay stubbed and the strict fetch default never trips.
const queuedReply: Job = {
  id: 11,
  name: 'someday',
  workspace: '/repo',
  prompt: 'review the diff',
  spawnMode: 'new',
  enabled: true,
  queued: true,
  scheduleKind: 'once',
  nextRunAt: '2026-11-05T23:00:00Z',
  onMissed: 'skip',
  overlap: 'run',
  keepAlive: true,
  runWhenIdle: true,
  createdAt: '2026-11-05T22:00:00Z',
}

const queueBodies: Array<Record<string, unknown>> = []
let queueStatus = 201

describe('QueueComposer', () => {
  beforeEach(() => {
    queueBodies.length = 0
    queueStatus = 201
    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request, init?: RequestInit) => {
        const path = String(url)
          .replace(/^https?:\/\/[^/]+/, '')
          .split('?')[0]
        if (path === '/api/files')
          return Promise.resolve(Response.json({ items: [{ path: 'queued.go' }] }))
        if (path === '/api/jobs/queue' && init?.method === 'POST') {
          queueBodies.push(JSON.parse(String(init.body)))
          if (queueStatus !== 201) {
            return Promise.resolve(
              Response.json(
                { error: 'invalid_request', message: 'name is required' },
                { status: queueStatus },
              ),
            )
          }
          return Promise.resolve(Response.json(queuedReply))
        }
        throw new Error(`unexpected fetch ${init?.method ?? 'GET'} ${path}`)
      }),
    )
  })

  afterEach(() => {
    vi.unstubAllGlobals()
  })

  function renderComposer(props: Partial<Parameters<typeof QueueComposer>[0]> = {}) {
    return render(
      <QueueComposer
        workspaces={['/repo', '/other']}
        models={['model-a']}
        toolOptions={[
          { name: 'builtin:read', source: 'built-in', enabled: false, readOnly: false },
          { name: 'repo_search', source: 'mcp:repo', enabled: true, readOnly: false },
        ]}
        onQueued={() => {}}
        onCancel={() => {}}
        {...props}
      />,
    )
  }

  it('requires a prompt beside the shared facts before submitting', async () => {
    const user = userEvent.setup()
    renderComposer()

    expect(screen.getByText('Prompt is required.')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Queue prompt' })).toBeDisabled()

    await user.type(screen.getByRole('textbox', { name: /^Name/ }), 'someday')
    await user.type(screen.getByLabelText(/Workspace directory/), '/repo')
    expect(screen.getByRole('button', { name: 'Queue prompt' })).toBeDisabled() // prompt still empty

    await user.type(screen.getByRole('textbox', { name: /^Prompt/ }), 'review the diff')
    expect(screen.getByRole('button', { name: 'Queue prompt' })).toBeEnabled()
  })

  it('completes_prompt_workspace', async () => {
    const user = userEvent.setup()
    renderComposer()
    await user.type(screen.getByRole('combobox', { name: /Workspace directory/ }), '/repo')

    const prompt = screen.getByRole('textbox', { name: /Prompt/ })
    await user.type(prompt, '@fi')
    await screen.findByRole('listbox', { name: 'Path suggestions' })
    await user.tab()
    expect(prompt).toHaveValue('@queued.go ')
  })

  it('sends only the fields the queue endpoint accepts', async () => {
    const user = userEvent.setup()
    const onQueued = vi.fn()
    render(
      <QueueComposer
        workspaces={[]}
        models={['model-a']}
        toolOptions={[]}
        onQueued={onQueued}
        onCancel={() => {}}
      />,
    )

    await user.type(screen.getByRole('textbox', { name: /^Name/ }), 'someday')
    await user.type(screen.getByLabelText(/Workspace directory/), '/repo')
    await user.type(screen.getByRole('textbox', { name: /^Prompt/ }), 'review the diff')
    await user.type(screen.getByLabelText(/^Model/), 'model-a')
    await user.click(screen.getByRole('button', { name: 'Queue prompt' }))

    await waitFor(() => expect(onQueued).toHaveBeenCalledWith(queuedReply))
    expect(queueBodies).toHaveLength(1)
    expect(queueBodies[0]).toEqual({
      name: 'someday',
      workspace: '/repo',
      prompt: 'review the diff',
      model: 'model-a',
      permission: '',
      toolsCustom: false,
      tools: '',
      triggerCommand: '',
      triggerOn: 'success',
    })
  })

  it('carries the custom tool set and pre-run command through', async () => {
    const user = userEvent.setup()
    renderComposer()

    await user.type(screen.getByRole('textbox', { name: /^Name/ }), 'someday')
    await user.type(screen.getByLabelText(/Workspace directory/), '/repo')
    await user.type(screen.getByRole('textbox', { name: /^Prompt/ }), 'review the diff')
    await user.click(screen.getByRole('checkbox', { name: 'Custom tool set' }))
    await user.click(screen.getByRole('checkbox', { name: /builtin:read/ }))
    await user.type(screen.getByLabelText(/Pre-run command/), 'git pull --ff-only')
    await user.selectOptions(screen.getByLabelText(/Run the job when the command/), 'error')

    await user.click(screen.getByRole('button', { name: 'Queue prompt' }))
    await waitFor(() => expect(queueBodies).toHaveLength(1))
    expect(queueBodies[0]).toMatchObject({
      toolsCustom: true,
      tools: 'builtin:read',
      triggerCommand: 'git pull --ff-only',
      triggerOn: 'error',
    })
  })

  it('surfaces a refused queue and stays open', async () => {
    queueStatus = 400
    const user = userEvent.setup()
    const onQueued = vi.fn()
    render(
      <QueueComposer
        workspaces={[]}
        models={[]}
        toolOptions={[]}
        onQueued={onQueued}
        onCancel={() => {}}
      />,
    )

    await user.type(screen.getByRole('textbox', { name: /^Name/ }), 'someday')
    await user.type(screen.getByLabelText(/Workspace directory/), '/repo')
    await user.type(screen.getByRole('textbox', { name: /^Prompt/ }), 'review the diff')
    await user.click(screen.getByRole('button', { name: 'Queue prompt' }))

    expect(await screen.findByText(/name is required/)).toBeInTheDocument()
    expect(onQueued).not.toHaveBeenCalled()
    expect(screen.getByRole('dialog', { name: 'Queue a prompt' })).toBeInTheDocument()
    // the refusal reads as an alert and renders in the scroll body above the
    // action footer, where a sticky mobile bar can never cover it
    expect(screen.getByRole('alert')).toHaveTextContent(/name is required/)
    expect(document.querySelector('.editor-scroll')).toContainElement(
      screen.getByText(/name is required/),
    )
  })

  it('states the fixed policy as text instead of controls', () => {
    renderComposer()

    expect(
      screen.getByText(/Runs once its provider has been quiet for a minute/),
    ).toBeInTheDocument()
    // nothing the queue pins may pose as an editable control here
    expect(screen.queryByRole('checkbox', { name: 'Run when idle' })).not.toBeInTheDocument()
    expect(
      screen.queryByRole('checkbox', { name: /Keep the session running/ }),
    ).not.toBeInTheDocument()
    expect(screen.queryByLabelText(/Session start/)).not.toBeInTheDocument()
    expect(screen.queryByLabelText(/Fire at/)).not.toBeInTheDocument()
  })

  it('asks before discarding typed content and stays mounted on cancel', async () => {
    const user = userEvent.setup()
    const onCancel = vi.fn()
    render(
      <QueueComposer
        workspaces={['/repo']}
        models={[]}
        toolOptions={[]}
        onQueued={() => {}}
        onCancel={onCancel}
      />,
    )

    await user.type(screen.getByRole('textbox', { name: /^Prompt/ }), 'review the diff')
    await user.keyboard('{Escape}')

    expect(onCancel).not.toHaveBeenCalled()
    expect(screen.getByRole('dialog', { name: 'Discard changes?' })).toBeInTheDocument()

    await user.click(screen.getByRole('button', { name: 'Keep editing' }))
    expect(screen.getByRole('dialog', { name: 'Queue a prompt' })).toBeInTheDocument()
    expect(onCancel).not.toHaveBeenCalled()
  })

  it('closes an untouched composer directly on escape', async () => {
    const user = userEvent.setup()
    const onCancel = vi.fn()
    render(
      <QueueComposer
        workspaces={[]}
        models={[]}
        toolOptions={[]}
        onQueued={() => {}}
        onCancel={onCancel}
      />,
    )

    await user.keyboard('{Escape}')
    expect(onCancel).toHaveBeenCalledTimes(1)
  })

  it('guards the cancel button and discards only on confirm', async () => {
    const user = userEvent.setup()
    const onCancel = vi.fn()
    renderComposer({ onCancel })

    await user.type(screen.getByRole('textbox', { name: /^Prompt/ }), 'review the diff')
    await user.click(screen.getByRole('button', { name: 'Cancel' }))
    expect(onCancel).not.toHaveBeenCalled()
    expect(screen.getByRole('dialog', { name: 'Discard changes?' })).toBeInTheDocument()

    // keeping the text leaves the composer mounted and still guarded
    await user.click(screen.getByRole('button', { name: 'Keep editing' }))
    expect(screen.queryByRole('dialog', { name: 'Discard changes?' })).not.toBeInTheDocument()
    expect(onCancel).not.toHaveBeenCalled()

    // the same button then settles into the real close
    await user.click(screen.getByRole('button', { name: 'Cancel' }))
    await user.click(screen.getByRole('button', { name: 'Discard' }))
    expect(onCancel).toHaveBeenCalledTimes(1)
  })

  it('closes an untouched composer directly on cancel', async () => {
    const user = userEvent.setup()
    const onCancel = vi.fn()
    renderComposer({ onCancel })

    await user.click(screen.getByRole('button', { name: 'Cancel' }))
    expect(onCancel).toHaveBeenCalledTimes(1)
  })

  it('keeps the action footer inside the form beside a scroll body', () => {
    // jsdom cannot lay out the mobile form, so this pins the structure its
    // CSS bounds: fields scroll, actions stand outside the scroll region as
    // a direct form child so the native submit survives
    renderComposer()

    const form = document.querySelector('form')!
    const scroll = form.querySelector('.editor-scroll')
    const actions = form.querySelector('.editor-actions')
    // theme.css keys the mobile bounds on this class pair
    expect(form.closest('.modal.job-editor')).not.toBeNull()
    expect(scroll).not.toBeNull()
    expect(actions!.parentElement).toBe(form)
    expect(scroll).toContainElement(screen.getByRole('textbox', { name: /^Prompt/ }))
    expect(scroll!.contains(screen.getByRole('button', { name: 'Queue prompt' }))).toBe(false)
    expect(form.contains(screen.getByRole('button', { name: 'Queue prompt' }))).toBe(true)
    expect(form.contains(screen.getByRole('button', { name: 'Cancel' }))).toBe(true)
  })
})
