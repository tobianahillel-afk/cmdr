# CMDR Unified Local Application Server (`cmd/cmdr-app`)

`cmd/cmdr-app` launches the unified single-origin CMDR HTTP/HTML application composing all four CMDR product surfaces over one durable workspace (`UnifiedCMDRWorkspace`):

- **Unified Application Shell:** `GET /` (permission-gated navigation across authorized products)
- **Command:** `/command/work-queue`, `/command/incident-detail`, `/command/incidents`, `/command/tasks`, `/command/bulk`, `/command/escalations`
- **Investigate:** `/investigate/event-search`, `/investigate/jobs`, `/investigate/cases`, `/investigate/hunts`, `/investigate/saved-queries`, `/investigate/timeline`, `/case-timeline`
- **CMDR Studio:** `/studio/library`, `/studio/tools`, `/studio/skills`, `/studio/tool-calls`, `/studio/control-room`
- **Platform Settings:** `/settings/context`, `/settings/secrets`, `/settings/dependencies`

## Launch Locally

From `product-runtime/command-investigate-host`:

```bash
go run ./cmd/cmdr-app -addr 127.0.0.1:8080
```

To persist state across restarts, pass an explicit durable workspace directory:

```bash
go run ./cmd/cmdr-app -addr 127.0.0.1:8080 -workspace-dir /tmp/cmdr-lab
```

## Personas & Security Boundaries

- **Loopback-only:** refuses any non-loopback listen host (e.g. `0.0.0.0`).
- **Ephemeral cryptographic credentials:** generated per run from `crypto/rand` and printed to stdout.
  - `operator`: authorized across Command, Investigate, CMDR Studio, and Platform Settings.
  - `command-only`: authorized strictly for Command (`403 Permission Denied` on Investigate, CMDR Studio, and Platform Settings).
- **Local exploration only:** uses durable first-party local JSON stores and synthetic seeded fixtures; not a production IAM, SIEM connector, or release build.
