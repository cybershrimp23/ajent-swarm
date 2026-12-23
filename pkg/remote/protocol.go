// Package remote defines the authenticated connector protocol and its client.
// Connectors dial out; the central server never connects to a remote host.
package remote

import (
	"encoding/json"

	"github.com/jentfoo/ajent/pkg/ctl"
	"github.com/jentfoo/ajent/pkg/session"
)

const (
	Protocol         = 1
	Path             = "/api/agent"
	RegistrationPath = "/api/agent/register"

	TypeHello           = "hello"
	TypeWelcome         = "welcome"
	TypeRegister        = "register"
	TypeRegistered      = "registered"
	TypeUnregister      = "unregister"
	TypeBackfill        = "backfill"
	TypeEvent           = "event"
	TypeCall            = "call"
	TypeReply           = "reply"
	TypeTranscript      = "transcript"
	TypeTranscriptReply = "transcript.reply"
	TypeError           = "error"
	TypePing            = "ping"
	TypePong            = "pong"
	TypeBye             = "bye"
)

// Frame is one connector message. Type selects the payload interpretation.
type Frame struct {
	Type       string             `json:"type"`
	ID         string             `json:"id,omitempty"`
	Seq        uint64             `json:"seq,omitempty"`
	SessionID  string             `json:"sessionId,omitempty"`
	Protocol   int                `json:"protocol,omitempty"`
	HostName   string             `json:"hostName,omitempty"`
	Instance   *ctl.Instance      `json:"instance,omitempty"`
	Hello      *ctl.Hello         `json:"hello,omitempty"`
	Method     string             `json:"method,omitempty"`
	Params     json.RawMessage    `json:"params,omitempty"`
	Result     json.RawMessage    `json:"result,omitempty"`
	Error      *ctl.Error         `json:"error,omitempty"`
	Event      *ctl.Event         `json:"event,omitempty"`
	Backfill   *Backfill          `json:"backfill,omitempty"`
	Transcript *TranscriptRequest `json:"transcript,omitempty"`
	Entries    []session.Entry    `json:"entries,omitempty"`
	Cursor     string             `json:"cursor,omitempty"`
	Reason     string             `json:"reason,omitempty"`
}

// Backfill is a connector-local snapshot and transcript branch.
type Backfill struct {
	State     ctl.State       `json:"state"`
	Entries   []session.Entry `json:"entries"`
	Watermark uint64          `json:"watermark"`
	Cursor    string          `json:"cursor,omitempty"`
}

// TranscriptRequest asks the connector to read the remote session's tree.
// Head is empty for a full tree, otherwise only that branch is returned.
type TranscriptRequest struct {
	Head   string `json:"head,omitempty"`
	Before string `json:"before,omitempty"`
	Limit  int    `json:"limit,omitempty"`
}
