import type { ReactElement, ReactNode } from 'react'

import { ChainLinkIcon } from '../ui/icons'
import { PromptEditor, sessionSource, workspaceSource } from '../ui/PromptEditor'
import { useAuth } from '../providers/auth'
import { WorkspaceSelect } from '../ui/LaunchFormFields'
import type { QueueFollowForm } from './useQueueFollowForm'

// queueSubmitLabel names the submit action for both shells' footers.
export function queueSubmitLabel(): string {
  return 'Chain new session'
}

// QueueFields renders the shared follow-up form body: the optional final
// prompt, the required start prompt, the optional pre-delivery command and
// the launch facts for the session the submit creates. Both shells (the
// desktop modal and the mobile pushed screen) render it verbatim, each
// passing its own footer of submit affordances.
export function QueueFields({
  form,
  footer,
}: {
  form: QueueFollowForm
  footer?: ReactNode
}): ReactElement {
  const { home } = useAuth()
  return (
    <form
      onSubmit={(ev) => {
        ev.preventDefault()
        void form.submit()
      }}
    >
      <h2 className="modal-title">
        <span className="chain-name-chip">{form.parentName}</span>
        <span className="chain-link" aria-hidden="true">
          <ChainLinkIcon size={14} />→
        </span>
        <span className="chain-name-chip">
          {form.name.trim() !== '' ? form.name.trim() : 'new session'}
        </span>
      </h2>
      <p className="muted small-note">
        Chaining a session launches right after {form.parentName} completes.
      </p>

      <label className="prompt-field">
        Final prompt for {form.parentName} (optional)
        <PromptEditor
          rows={3}
          placeholder={`Ask ${form.parentName} one last thing. Its answer rides the follow-up's start prompt.`}
          value={form.finalPrompt}
          onChange={form.setFinalPrompt}
          source={sessionSource(form.parentId)}
          popoverClassName="prompt-pop"
        />
      </label>

      <label className="prompt-field">
        Session start prompt (required)
        <PromptEditor
          rows={4}
          placeholder={`What should the follow-up session begin with once ${form.parentName} finishes?`}
          value={form.startPrompt}
          onChange={form.setStartPrompt}
          source={workspaceSource(form.workspace)}
          popoverClassName="prompt-pop"
        />
      </label>

      <label className="prompt-field">
        Pre-run command (optional)
        <input
          placeholder="e.g. git status --short"
          value={form.command}
          onChange={(ev) => form.setCommand(ev.target.value)}
        />
      </label>
      {form.command.trim() !== '' && (
        <p className="muted small-note">
          Runs via sh -c just before the handoff, its output leading the start prompt.
        </p>
      )}

      <span className="check-row">
        <input
          type="checkbox"
          id="queue-stop-parent"
          checked={form.stopParent}
          onChange={(ev) => form.setStopParent(ev.target.checked)}
        />
        <label htmlFor="queue-stop-parent">Stop the parent session once the child starts</label>
      </span>
      {form.stopParent && (
        <p className="muted small-note">
          The parent stops once the handoff lands. A held seat keeps it running.
        </p>
      )}

      <h3 className="section-title">Follow-up session</h3>
      <label className="prompt-field">
        Session name (optional)
        <input
          placeholder="Labels it in the rail and switcher; empty names it from the start prompt"
          value={form.name}
          onChange={(ev) => form.setName(ev.target.value)}
        />
      </label>
      <WorkspaceSelect
        form={form}
        workspaceOptions={form.workspaceOptions}
        home={home}
        customPathTestId="queue-custom-workspace"
      />

      {form.error && (
        <p className="error-text" role="alert">
          {form.error}
        </p>
      )}
      {footer}
    </form>
  )
}
