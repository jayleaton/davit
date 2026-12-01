# Box balancer protocol (`davit.balancer.v1`)

With several davit hosts, a box balancer decides which host each `davit box` command runs on. The CLI asks
the balancer over HTTP, then reaches the chosen host itself (over ssh:// or the host's http(s):// API), exactly
as it reaches a single `--host`. The balancer only picks. Box traffic (syncs, exec streams, ssh) never passes
through it, and it never needs the client's SSH keys.

This page is the open contract. Anything that serves `POST` with the request and response below is a balancer:
a small script, a service you already run, or a fleet manager. davit ships no balancer of its own.

Without a balancer configured, nothing changes: davit uses the saved host (or the local daemon socket), as
before.

## Client setup

Balancer settings live in the client config, `~/.config/davit/client.json` (macOS:
`~/Library/Application Support/davit/client.json`), beside the default host that `davit connect` saves:

```json
{
  "host": "ssh://davit@host-a.example.net",
  "balancerUrls": [
    "https://balancer-1.example.net/box/pick",
    "https://balancer-2.example.net/box/pick"
  ],
  "fallbacks": ["ssh://davit@host-a.example.net", "ssh://davit@host-b.example.net"],
  "localFallback": true
}
```

| Field | Meaning |
| ----- | ------- |
| `balancerUrls` | Balancer endpoints (http:// or https://), asked in order. A second URL is for a high-availability pair. |
| `balancerTokenEnv` | Name of an environment variable that holds a bearer token for the balancer (see [Authentication](#authentication)). |
| `fallbacks` | Hosts tried in order when no balancer answers. Each is a host as `--host` takes it. `host` is tried after them. |
| `localFallback` | When no balancer and no fallback host can be reached, run boxes on this machine (default `false`). |

Commands:

```sh
davit client-config --set-balancer https://balancer-1.example.net/box/pick,https://balancer-2.example.net/box/pick
davit client-config --clear-balancer
davit client-config --set-fallbacks davit@host-a.example.net,davit@host-b.example.net   # "" clears them
davit client-config --local-fallback=true
```

`$DAVIT_BALANCER_URL` (comma-separated) replaces `balancerUrls` for one shell or one command.

### Which host a box command uses

1. `--host`, `--api-url`, `$DAVIT_HOST` or `$DAVIT_API_URL`: always that endpoint. The balancer is not asked.
2. A balancer is configured: the balancer URLs, in order. The first URL that answers decides. An unreachable
   URL, a timeout (5 s), an HTTP 5xx, or a malformed answer moves on to the next URL. An HTTP 4xx stops there:
   it is a configuration problem (exit 3 for 401, 4 for 403, otherwise 2).
3. No balancer answered: `fallbacks`, then `host`, in order. The first host whose daemon answers is used.
4. None of them answered and `localFallback` is true: this machine (see [Decision `local`](#decision-local)).
   Otherwise the command fails with exit 7.

The balancer is asked only for commands that place or use one box: `box run`, `up`, `down`, `ssh`, `sync`,
`rm`, `image build` and `image update`. `box ls`, `gc`, `pin`, `unpin`, `image rm` and `image prune` use
`host` (else the first of `fallbacks`). Pass `--host` to run them on another host.

## Request

`POST <balancerUrl>` with `Content-Type: application/json` and `Accept: application/json`:

```json
{
  "protocolVersion": 1,
  "project": "webapp",
  "instance": "feat-login",
  "worktree": {
    "id": "sha256:9c8f0d…",
    "branch": "feat/login",
    "origin": "example/webapp"
  },
  "operation": "run",
  "needs": {
    "cpus": 2,
    "memoryBytes": 4294967296,
    "diskBytes": 8589934592,
    "requireImage": false
  },
  "client": {
    "hostname": "laptop",
    "os": "darwin",
    "arch": "arm64",
    "hasLocalDaemon": false
  },
  "excludeHosts": []
}
```

| Field | Meaning |
| ----- | ------- |
| `protocolVersion` | `1`. |
| `project` | The box's project name ([Names](project-boxes.md#names)). |
| `instance` | The instance name. Absent for `image_build` and `image_update`. |
| `worktree` | Absent outside a git work tree. `id` is the SHA-256 of the client's hostname and the worktree's root path, so a balancer can tell two worktrees apart without seeing local paths. `branch` is the current branch. `origin` is `OWNER/REPO` of the `origin` remote. |
| `operation` | What the command does; see [Operations](#operations-and-affinity). |
| `needs` | What the command asked for: `cpus`, `memoryBytes` and `diskBytes` are present only when given (`--cpus`, `--memory`, `--disk`); otherwise the host's defaults apply. `arch`, when present, is the guest architecture (`amd64`, `arm64`); absent means the balancer's default. `requireImage` is true when the project image must already exist on the host (`image_update`). |
| `client` | The machine asking. `hasLocalDaemon` is true when a davit daemon answers on this machine's socket. |
| `excludeHosts` | Host `id`s the client failed to reach during this command. Never pick them again. |

### Operations and affinity

A box lives on one host's disk. Boxes are never moved between hosts, so most operations must go to the host
that already holds the box.

| `operation` | Command | May the box be placed on another host? |
| ----------- | ------- | -------------------------------------- |
| `run` | `box run` | Yes, when it has no box yet or its host is gone (a fresh box starts there). |
| `up` | `box up` | Yes, as for `run`. |
| `sync_push` | `box sync` | Yes, as for `run`. |
| `image_build` | `box image build` | Yes. |
| `down` | `box down` | No: only the host that holds the box. |
| `ssh` | `box ssh` | No. |
| `sync_pull` | `box sync --pull` | No. |
| `rm` | `box rm` | No. |
| `image_update` | `box image update` | No: only a host that holds the project image. |

Rules for a balancer:

- When a host holds the instance `(project, instance)`, answer with that host for every operation while it is
  reachable, even when another host has more room. The box's disk and warm caches are there.
- For `down`, `ssh`, `sync_pull`, `rm` and `image_update`, never answer with another host, and never with
  `local`. When the owning host is offline, answer `unavailable` and name the host in `warning`.
- For `run`, `up`, `sync_push` and `image_build`, a new placement (or a failover from an offline owner) may go
  anywhere. Prefer a host that already has the project image. When a failover starts a fresh box, say so in
  `warning`: the old box's files are not on the new host.

## Response

`200 OK` with `Content-Type: application/json`:

```json
{
  "protocolVersion": 1,
  "decision": "remote",
  "host": {
    "id": "host-a",
    "target": "ssh://davit@host-a.example.net",
    "arch": "amd64",
    "tier": 0,
    "reason": "worktree_affinity",
    "hasProjectImage": true,
    "existingBox": true,
    "waitRecommended": false
  },
  "fallbacks": [
    {
      "id": "host-b",
      "target": "ssh://davit@host-b.example.net",
      "arch": "amd64",
      "tier": 1,
      "reason": "next_tier_least_load",
      "hasProjectImage": true,
      "existingBox": false
    }
  ],
  "localFallbackAllowed": true,
  "warning": null,
  "reportUnreachableUrl": "https://balancer-1.example.net/box/unreachable"
}
```

| Field | Meaning |
| ----- | ------- |
| `protocolVersion` | `1`. Any other value counts as a malformed answer (the next URL is asked). |
| `decision` | `remote`, `local` or `unavailable`. |
| `host` | With `remote`: the host to use. `id` is the balancer's stable name for it. `target` is how the client reaches it (see [Target rules](#target-rules)). `tier`, `reason`, `hasProjectImage` and `existingBox` are informational. `waitRecommended: true` means the host is full but should be used anyway (it holds the box); the command queues there for capacity (`--wait`). |
| `fallbacks` | With `remote`: more hosts, in order, to try when `host` cannot be reached. Empty for operations that must stay on the owning host. |
| `localFallbackAllowed` | Informational: whether the balancer would allow `local` for this request. |
| `warning` | A message the CLI prints on stderr (for example why a failover happened). `null` or absent for none. |
| `reason` | With `unavailable`: `capacity` when every eligible host is full (the CLI exits 8); anything else exits 7. |
| `reportUnreachableUrl` | Optional http(s):// URL the client posts to when a host it was given cannot be reached. |

### Decision `remote`

The client checks `host.target`, connects to it and asks its daemon for `/v1/capabilities` before changing
anything. If that fails because the host cannot be reached (connection refused, timeout, ssh cannot connect,
or no daemon runs there), the client:

1. posts `{"protocolVersion": 1, "hostId": "<id>", "target": "<target>", "error": "<message>"}` to
   `reportUnreachableUrl` (best effort, 2 s timeout, the answer is ignored), and
2. tries the next entry of `fallbacks`.

When every host in the answer fails, the client asks the balancer once more with those host ids in
`excludeHosts`. If that answer's hosts fail too, the command fails with exit 7. Any other error from a host
(authentication, a refused request) is the command's result: the client does not move on.

### Decision `local`

Every remote host is full, offline or unsuitable, and the balancer lets the client use its own hardware.

- When a davit daemon runs on this machine, the box runs there.
- Otherwise the command stops with exit **9** and error code `local_fallback` (with `--json`, an `error`
  event with `"code": "local_fallback"`). davit does not quietly drop VM isolation: the agent or script decides
  whether to run the command on the host. `davit box run --local-exec … -- CMD` runs `CMD` in the current
  directory on this machine and exits with its status.

The same applies when the client falls back to this machine on its own (`localFallback`, no balancer
answering).

### Decision `unavailable`

No host can take the request and `local` is not allowed (for example `box ssh` to a box whose host is offline).
The CLI prints `warning` and exits 7, or 8 when `reason` is `capacity`.

## Target rules

The client accepts a `target` from a balancer only when all of these hold. A rejected target is skipped with a
warning, as if it could not be reached.

- The scheme is `ssh://`, `https://` or `http://`. `unix://` is never accepted from a balancer: it names only
  this machine's own daemon.
- It does not start with `-`, and neither its host, its user nor any query value starts with `-` (so nothing
  in it can be read as an ssh option).
- It has a host, and no password (`user:password@`).
- It holds no whitespace, control or non-ASCII characters, and none of ``; & | $ ` ' " < > ( ) { } \ * ! ~ ^ # %``.
  Percent-encoding is refused because it could hide any of them.
- It has no `key=` query parameter: a balancer never chooses which local file ssh reads as an identity. Use
  `jump=` for a jump box; the client's own ssh configuration and keys do the rest.

Balancer implementations should apply the same rules to the targets they store.

## Authentication

A balancer reachable only on a private network (a tailnet, a VPN, mutual TLS) needs nothing from the client.

Otherwise set a bearer token. The client sends `Authorization: Bearer <token>` with every pick request, taking
the token from `$DAVIT_BALANCER_TOKEN`, else from the environment variable that `balancerTokenEnv` names (so
the token itself stays out of `client.json`). The token goes to `reportUnreachableUrl` only when that URL has
the same scheme and host as the balancer URL that answered. https:// balancers are checked against the system
roots plus `$DAVIT_CA_FILE`.

## Exit codes

On top of davit's usual exit codes:

| Exit | When |
| ---- | ---- |
| 2, 3, 4 | A balancer answered 4xx (3: 401, 4: 403). |
| 7 | `unavailable`; or no balancer, fallback host or local fallback could be used; or every host offered could not be reached. |
| 8 | `unavailable` with `reason: "capacity"`. |
| 9 | The box was sent to this machine, which runs no davit daemon (`local_fallback`). |

## Guidance for balancer implementations

- Answer quickly: the client gives up on a URL after 5 s.
- A host's davit daemon reports what a balancer needs at `GET /v1/capabilities` (architecture, CPU and memory
  limits and allocations, disk free space and floor) and its boxes and project images at `GET /v1/vms` and
  `GET /v1/snapshots`.
- When a host's hard CPU cap is lower than its davit CPU allocation limit (for example a 24-vCPU allocation
  under a 16-thread systemd `CPUQuota`), weigh real load against the hard cap. A reasonable default is to stop
  placing new boxes on a host once its allocation would pass the limit or its 1-minute load average reaches 95%
  of the hard cap, while another host has room.
- Hold a short lease for each pick (the box takes a few seconds to show up in the host's own numbers), so a
  burst of picks does not land on one host.
- Treat a report to `reportUnreachableUrl` as a hint: confirm it (or wait a short time) before taking the host
  out of rotation.

## Reference example

A minimal balancer with two hosts, in Python. It keeps a box on the host that holds it, puts new boxes on the
host with fewer boxes, and never offers `local`:

```python
import json, subprocess
from http.server import BaseHTTPRequestHandler, HTTPServer

HOSTS = {"host-a": "ssh://davit@host-a.example.net", "host-b": "ssh://davit@host-b.example.net"}
STRICT = {"down", "ssh", "sync_pull", "rm", "image_update"}

def boxes(target):
    """The host's boxes, or None when it cannot be reached."""
    out = subprocess.run(["davit", "--host", target, "--json", "box", "ls"], capture_output=True, text=True)
    for line in out.stdout.splitlines():
        event = json.loads(line)
        if event["event"] == "result":
            return event["data"]["items"] or []
    return None

class Pick(BaseHTTPRequestHandler):
    def do_POST(self):
        req = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        load = {i: boxes(t) for i, t in HOSTS.items() if i not in req["excludeHosts"]}
        up = {i: HOSTS[i] for i, b in load.items() if b is not None}
        instance = req.get("instance") or "image"
        owner = next((i for i in up if any(x["project"] == req["project"] and x["instance"] == instance
                                           for x in load[i])), None)
        if owner:
            ranked = [owner]
        elif req["operation"] in STRICT:
            ranked = []
        else:
            ranked = sorted(up, key=lambda i: len(load[i]))
        if ranked:
            hosts = [{"id": i, "target": up[i], "tier": 0} for i in ranked]
            resp = {"decision": "remote", "host": hosts[0], "fallbacks": [] if owner else hosts[1:]}
        else:
            resp = {"decision": "unavailable", "warning": "no reachable host holds " + req["project"] + "/" + instance}
        body = json.dumps({"protocolVersion": 1, **resp}).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(body)

HTTPServer(("127.0.0.1", 8421), Pick).serve_forever()
```

```sh
davit client-config --set-balancer http://127.0.0.1:8421/pick --set-fallbacks davit@host-a.example.net
davit box run -- make test
```
