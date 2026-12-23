# ajent-swarm

[![license](https://img.shields.io/badge/license-MIT-blue.svg)](https://github.com/jentfoo/ajent-swarm/blob/main/LICENSE)
[![Tests - Main Push](https://github.com/jentfoo/ajent-swarm/actions/workflows/tests-main.yml/badge.svg)](https://github.com/jentfoo/ajent-swarm/actions/workflows/tests-main.yml)
[![Vibe-Scale 4.0(V2|U2|T1): Vibed code with gaps](https://img.shields.io/badge/Vibe--Scale%204.0(V2%7CU2%7CT1)-Vibed%20code%20with%20gaps-ff7f0e)](https://github.com/vibesdk/vibe-scale/blob/main/scale/vibe-4.md#v2-u2-t1-score-40--vibed-code-with-gaps)

Central controller for managing multiple [ajent](https://github.com/jentfoo/ajent) sessions from a browser. Swarm runs on the machine where your agents run and gives you one place to watch them all, jump into any conversation, and put routine prompts on a schedule.

The project is deliberately local-first and single-user. It serves one unix account and keeps its state under `~/.ajent/swarm/`. It manages local ajent sessions directly and can also accept outbound connections from remote hosts. Swarm drives `ajent --serve` children rather than patching or replacing ajent, so a working terminal setup is all you need.

Feedback is welcome. Please open issues if you have any suggestions or comments.

## You might like ajent-swarm if:

* You prefer using `ajent`, and want a way to orchestrate several sessions concurrently.
* You want to automate recurring or scheduled tasks with agent sessions. Get an over-night review of recent work, or periodic deep reviews.
* You want A mobile web view that lets you review and direct ajent sessions away from the computer.

## Requirements

- Linux or macOS with a unix user account (the login username is fixed to it)
- An `ajent` binary on `PATH`, or pass one via `--ajent-bin`
- Go 1.26+ if building from source
- Node and pnpm only for frontend work, the released binaries embed everything

## Install

Build and install the binary into `~/.local/bin/ajent-swarm`, no root required:

```sh
make install
```

The installed binary is **`~/.local/bin/ajent-swarm`**. To choose another
location, set `INSTALL_DIR`, for example `make install INSTALL_DIR="$HOME/bin"`.
There are no runtime dependencies beyond ajent itself.

For static binaries for all supported platforms instead, run `make release`;
they are written to `dist/ajent-swarm-<os>-<arch>`.

If `~/.local/bin` is not on your `PATH` yet, add it:

```sh
printf 'export PATH="$HOME/.local/bin:$PATH"\n' >> ~/.profile && . ~/.profile
```

Upgrades use `make install` again with the service stopped (`ajent-swarm stop`). State carries over untouched.

### Getting started

For those that would prefer to try `swarm` rather than read the docs:

1. Get ajent working in a terminal first, including at least one conversation with your model of choice. Swarm supervises and drives ajent, it does not configure providers for you.
2. Run `make install`, then use `ajent-swarm` from `~/.local/bin`. For a development build without installing, run `./bin/ajent-swarm` after `make build`.
3. Open `http://127.0.0.1:8282` in a browser. The first visit shows a bootstrap form to set your login password (loopback only). Sign in with your unix username.
4. Launch a session from the launcher and type into it like you would in the terminal. Prompts, approvals and mode changes all happen in the browser, while the agent runs headless on the host.
5. When things look good, switch to daemon mode and leave it running:

   ```sh
   ajent-swarm --daemon    # background, logs under <ajent home>/swarm/
   ajent-swarm status      # running or stopped
   ajent-swarm stop        # shut the service down
   ```

## Configuration

Run `ajent-swarm --help` for the full flag list. The useful knobs:

* `--host` / `--port` - where the service listens, default loopback on 8282
* `--daemon` - run detached in the background instead of the foreground
* `--state` - where state lives, defaulting to `<ajent home>/swarm/`
* `--password` - set or reset the login password from a terminal prompt
* `--kill-children-on-shutdown` - take running agents down when the service exits (they outlive it by default)

Only one instance may run per state directory.

## Remote hosts

A central swarm can manage sessions on other machines through small outbound
connectors. Remote hosts need no inbound ports. The central web UI and every
management API still require the normal user login; connector credentials are
separate and cannot authenticate to those APIs.

1. Terminate HTTPS at a reverse proxy on the central server, forwarding to
   swarm on loopback. Use a valid certificate and do not expose plain HTTP
   remotely. Plain `ws://` is accepted only for loopback development.
2. Sign in to central swarm and open **Global settings → Remote hosts → Add
   host**. Save the displayed registration token; it is shown once, expires
   after one hour, and works exactly once. Only its SHA-256 hash is stored.
3. Copy and run the complete displayed command once on the remote host. It
   includes the registration token directly:

   ```sh
   ~/.local/bin/ajent-swarm agent install \
     --server wss://swarm.example.com/api/agent \
     --registration-token swr_one_time_secret
   ```

   The token can appear in shell history and the installer's process list until
   redeemed or expired; treat it as sensitive during that window.

   Installation redeems the grant for a separate long-lived host secret, saves
   it in `~/.config/ajent-swarm/agent.json` (directory `0700`, file `0600`),
   and enables `ajent-swarm-agent.service` with `systemctl --user`. Later starts
   and reboots need no token. If the response is lost or the grant expires, ask
   the central user for a new registration token; replay is deliberately refused.

   Manage the connector with:

   ```sh
   systemctl --user status ajent-swarm-agent
   systemctl --user restart ajent-swarm-agent
   journalctl --user -u ajent-swarm-agent
   ```

   For a manual foreground setup instead, `ajent-swarm agent --config
   ~/.config/ajent-swarm/agent.json` uses the saved identity. Explicit
   `--server` and `--token` flags remain available for custom deployments.

4. Start `ajent --serve` normally on that host. The connector discovers it,
   performs transcript backfill locally, and registers it centrally. Remote
   sessions carry a host badge in the session list.

Each host has a unique revocable credential. **Revoke** closes its active
connections, prevents reconnects, and removes its remote roster. Connectors
reconnect with backoff; a network drop shows `reconnecting`, not a local
process exit.

The first remote release supports listing, live backfill/events, prompt and
control commands, dialogs, settings, stop through `/exit`, reconnect, and
rewind transcript reads. Remote launching, scheduled jobs, automatic recovery,
attachments, chains, workspace recall, and `@` file completion are not yet supported.
Operations that would otherwise execute or read files on the central host are
explicitly refused for remote sessions.

For offline enrollment while the central service is stopped,
`ajent-swarm add-host --name laptop` prints a one-time, one-hour registration
token. The authenticated UI is the normal administration path.

### Session grouping

The desktop session grid and mobile switcher have a **Group by** selector:
**None**, **Host**, **State**, **Existing group**, or **Host → State**. These
are visual headings only; they do not change the persistent manual groups
created by dragging sessions together. State headings use `online`,
`reconnecting`, `exited`, and `gone`, and local sessions appear under **This
host**.

### HAProxy and Docker

Both the browser stream (`/api/stream`) and connector stream (`/api/agent`) use
WebSockets. HAProxy must forward the upgrade to the swarm port and allow long
lived connections; a configuration that only proxies ordinary HTTP requests is
not sufficient. For example:

```haproxy
frontend swarm_https
    bind *:443 ssl crt /etc/haproxy/certs/swarm.internal.pem
    default_backend swarm

backend swarm
    option httpchk GET /api/me
    timeout server 1h
    timeout tunnel 1h
    server swarm-1 127.0.0.1:8282 check
```

Apply the same long `timeout tunnel`/`timeout server` policy to the frontend
and defaults sections as appropriate for the existing configuration. Keep the
application heartbeats enabled; they detect stale connections. If HAProxy logs
show rejected upgrades, verify its WebSocket support and that no middleware is
buffering or limiting request bodies. Registration history is bounded, but an
individual large transcript payload can still require a higher proxy limit.

Persist the central state directory across container replacement. In the
example layout below, `/home/containers/.ajent/swarm` is inside the container,
so `/home/containers/.ajent` or a narrower `/home/containers/.ajent/swarm` must
be a named volume or bind mount:

```yaml
services:
  ajent-swarm:
    volumes:
      - swarm-state:/home/containers/.ajent/swarm
volumes:
  swarm-state:
```

Without that mount, restarts recreate `swarm.db`: the UI returns to bootstrap,
and previously issued host tokens no longer exist. In request logs, HTTP 503
means `bootstrap_required`, HTTP 401 means missing/invalid user login, and
`status=0` on `/api/stream` or `/api/agent` means the WebSocket upgraded and
the log line was written when that connection closed. Check the corresponding
connector/server warning for the actual close reason.

