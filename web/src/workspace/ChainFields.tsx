import type { ReactElement, ReactNode } from 'react'

import { ChainLinkIcon } from '../ui/icons'
import { PromptEditor, sessionSource } from '../ui/PromptEditor'
import type { ChainForm } from './useChainForm'

// chainSubmitLabel names the submit action for both shells' footers.
export function chainSubmitLabel(editing: boolean, saving = false): string {
  if (saving) return editing ? 'Updating…' : 'Chaining…'
  return editing ? 'Update chain' : 'Chain sessions'
}

// ChainFields renders the shared chain editor body: the optional final
// prompt, the child prompt and the optional pre-delivery command. Both shells
// (the desktop modal and the mobile pushed screen) render it verbatim, each
// passing its own footer of submit affordances.
export function ChainFields({
  form,
  footer,
}: {
  form: ChainForm
  footer?: ReactNode
}): ReactElement {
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
        <span className="chain-name-chip">{form.childName}</span>
      </h2>
      <p className="muted small-note">
        {form.parentName} runs first, then hands its final prompt&rsquo;s answer to {form.childName}{' '}
        when one is set.
      </p>

      <label className="prompt-field">
        Final prompt for {form.parentName} (optional)
        <PromptEditor
          rows={3}
          disabled={form.finalRunning}
          placeholder={`Ask ${form.parentName} one last thing. Its answer rides ${form.childName}'s prompt.`}
          value={form.finalPrompt}
          onChange={form.setFinalPrompt}
          source={sessionSource(form.parentId)}
          popoverClassName="prompt-pop"
        />
      </label>
      {form.finalRunning && (
        <p className="muted small-note">
          This prompt already runs, only the child prompt may change.
        </p>
      )}

      <label className="prompt-field">
        Prompt for {form.childName}
        <PromptEditor
          rows={4}
          placeholder={`What should ${form.childName} pick up? Empty continues from ${form.parentName}.`}
          value={form.childPrompt}
          onChange={form.setChildPrompt}
          source={sessionSource(form.childId)}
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
          Runs via sh -c just before the handoff, its output leading {form.childName}&rsquo;s
          prompt.
        </p>
      )}

      <span className="check-row">
        <input
          type="checkbox"
          id="chain-stop-parent"
          checked={form.stopParent}
          onChange={(ev) => form.setStopParent(ev.target.checked)}
        />
        <label htmlFor="chain-stop-parent">Stop the parent session once the child starts</label>
      </span>
      {form.stopParent && (
        <p className="muted small-note">
          The parent stops once the handoff lands. A held seat keeps it running.
        </p>
      )}

      {form.error && (
        <p className="error-text" role="alert">
          {form.error}
        </p>
      )}
      {footer}
    </form>
  )
}
