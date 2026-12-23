package fleet

import (
	"context"

	"github.com/jentfoo/ajent/pkg/client"
	"github.com/jentfoo/ajent/pkg/ctl"
	"github.com/jentfoo/ajent/pkg/session"
)

// ControlConn is the session control surface used by one actor. Local and
// remote transports implement the same calls and event lifecycle.
type ControlConn interface {
	Call(ctx context.Context, method string, params, out any) (uint64, error)
	ClaimSeat(ctx context.Context, holder string, force bool) (bool, error)
	State(ctx context.Context) (ctl.State, uint64, error)
	Backfill(ctx context.Context) (ctl.State, []session.Entry, uint64, error)
	Submit(ctx context.Context, params ctl.SubmitParams) error
	Interrupt(ctx context.Context) (string, error)
	ModeCycle(ctx context.Context, back bool) (string, error)
	ModeSet(ctx context.Context, mode string) (string, error)
	ToolsSet(ctx context.Context, names []string) (ctl.ToolsSetResult, error)
	Models(ctx context.Context) (ctl.ModelsData, error)
	ModelSet(ctx context.Context, model string) (ctl.ModelSetResult, error)
	Settings(ctx context.Context) (ctl.SettingsData, error)
	SettingsSet(ctx context.Context, params ctl.SettingsSetParams) (ctl.SettingsSetResult, error)
	Rewind(ctx context.Context, head string) (string, error)
	QueueRecall(ctx context.Context) (ctl.RecallResult, error)
	Resolve(ctx context.Context, params ctl.ResolveParams) error
	AgentsList(ctx context.Context) (ctl.AgentsListResult, error)
	AgentsStop(ctx context.Context, params ctl.AgentsStopParams) (ctl.AgentsStopResult, error)
	Serve(handle func(ctl.Event))
	Done() <-chan struct{}
	Err() error
	Close()
}

// localControl adapts ajent's exported client without changing fleet commands.
type localControl struct{ *client.Conn }

// dialControl connects to one local Unix control socket.
func dialControl(inst ctl.Instance) (ControlConn, ctl.Hello, error) {
	conn, hello, err := client.Dial(inst.Socket)
	if err != nil {
		return nil, ctl.Hello{}, err
	}
	return localControl{conn}, hello, nil
}
