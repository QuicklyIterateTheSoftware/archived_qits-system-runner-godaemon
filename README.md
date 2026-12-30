# qits-system-runner-godaemon

The **target runner** in Go: the process that runs on every target node in a
`qits/qits-system-runner-go` container, holds a websocket to qits-system and
converges the node to the estate qits-system sends (lease containers, volumes,
the build plane, the node mirror, sign-ins, housekeeping). It replaces
`qits-system-runner-daemon` (Java/Quarkus native) one for one, under its own
image name during the staged rollout (`qits/qits-system-runner-go`; see
`.config/qits/release.yml`), with the same `QITS_SYSTEM_RUNNER_*` settings, exit codes, labels, container
and volume names, state volume and wire protocol, so an installed Java runner
rolls over onto a Go tag like onto any other (work item qits-4294).

**The Java runner is being archived as of 2026-12-24.** Every node runs this
runner; `qits-system-runner-daemon` and its library `qits-runner-javalib`
(qits-runner-protocol, qits-runner-toolkit) are archived. A Java class name or
`file:line` reference to the Java sources here and in `docs/PORTING.md` points
at the archived repository `archived_qits-system-runner-daemon` (the toolkit's
at the archived qits-runner-javalib); the porting record is kept as it was.

**Status.** The toolkit half (settings, registration, bearer, session, slot
ledger, heartbeat, health) and the domain's frame dispatch are ported. Every
area behind the dispatcher is an interface with a stub that reports
"not ported" (leases report FAILED with that detail, docker frames answer
FAILED, sign-ins fail). `docs/PORTING.md` is the brief for porting the areas.

## Layout

    cmd/qits-system-runner/     main: signal context, launcher.Main
    internal/launcher/          health | PRINT_VERSION | DECOMMISSION helper | settings | run
    internal/wiring/            builds the runner: one constructor per area (the seams)
    internal/session/           registration, client.json, bearer, websocket, Hello/Ack, gate,
                                heartbeats, backoff, invalid_client streak, slot ledger
    internal/dispatch/          the domain: frame dispatch, per-lease lanes, inventory
    internal/lanes/             ordered per-key work queues
    internal/health/            the healthCheck registry, docker/session/nodeInventory checks
    internal/settings/          every QITS_SYSTEM_RUNNER_* setting, node-volume record
    internal/runner/            shared types every area imports (Env, Session, Docker, ...)
    internal/{identity,exits,logging,heartbeat,statefile,buildinfo}
    internal/{leases,housekeeping,selfupdate,edge,signin,buildplane,nodemirror,facts,otlp}
                                one area each: interface + not-ported stub
    internal/contracts/         tests only: the consumer pacts (pacts/) and the call guard
    docker/Dockerfile           static build, smoke probes, docker:29.8.1-cli image
    docs/PORTING.md             Java class -> Go package map, contracts, checklists

## Java to Go

| Java (toolkit / system-runner)                         | Go                                    |
|--------------------------------------------------------|---------------------------------------|
| RunnerLauncher, Main                                   | internal/launcher                     |
| RunnerSettings, Main's settings parsers, NodeVolumeRecord, ExternalVolumes.parse | internal/settings |
| RunnerExit                                             | internal/exits                        |
| RunnerIdentity, SystemRunnerIdentity                   | internal/identity                     |
| Heartbeat                                              | internal/heartbeat                    |
| StateFile                                              | internal/statefile                    |
| RunnerRuntime, ControlSocket, RunnerSession            | internal/session (Runtime)            |
| Registration, ClientCredentials, Bearer, Http          | internal/session                      |
| SlotLedger                                             | internal/session (Ledger)             |
| HostFacts                                              | internal/session (ReadHostFacts)      |
| RunnerDomain                                           | session.Domain                        |
| NodeLifecycle                                          | session.Lifecycle (wiring.lifecycle)  |
| RunnerDocker, DockerCommand                            | internal/runner (Docker)              |
| HealthChecks, DefaultHealthChecks, NodeInventoryCheck, SessionFacts | internal/health          |
| SystemRunnerDomain                                     | internal/dispatch                     |
| SystemRunnerCodec, protocol records                    | qits-system-golib `protocol`          |
| DockerArgv, ContainerProcess, ContainersDriver         | qits-integrations-golib `docker`      |
| the area classes                                       | see docs/PORTING.md                   |

## Build and test

Low priority on shared hosts:

    nice -n 10 go build ./... && nice -n 10 go vet ./... && nice -n 10 go test ./...

`internal/contracts` needs cgo and `libpact_ffi`, as the release's build image has them; without
them test the rest: `go test $(go list ./... | grep -v internal/contracts)`.

The binary (static, CGO_ENABLED=0; no pact library in it, only the tests import one):

    CGO_ENABLED=0 go build -trimpath \
      -ldflags "-X qits.wohlben.eu/qits-system-runner-godaemon/internal/buildinfo.Version=<v>" \
      ./cmd/qits-system-runner

The image: see the header of `docker/Dockerfile`. Its build stage runs the
Java image's two smoke probes (`QITS_SYSTEM_RUNNER_PRINT_VERSION=1` prints the
stamped version; a bare start exits 2).

## Session files per project

Every WORKSPACE lease of a node mounts one credential volume at
`/claude-home`: the sign-in, the settings and the plugins are shared. The
session files are not, when the lease names its `project` (qits-4739). The
runner then keeps a volume per project, `qits-system-runner-sessions-<project>-<id8>`,
and mounts it over the paths in `internal/leases/slots/sessions.go`: transcripts,
history, plans, telemetry, logs (the MCP logs below `.cache` too). A lease
without a project sees the shared files, as before.

- It needs docker 26 or newer. On an older one the lease fails and says so. It
  never falls back to the shared files.
- A short helper container makes the paths before the first lease of a project.
- The volume outlives its leases and every purge. The decommission removes it.

## Where the node mirror keeps its repositories

The git repositories are a directory of the host, `/srv/qits/mirror/githost/<project id>/<name>.git` (qits-5400,
`internal/nodemirror/directory.go`), beside `/srv/qits/workspaces`. A container that mounts `/srv/qits` can hard-link the one
into the other; between two docker volumes that is impossible. The mirror and the release containers mount the directory through
the volume `qits-system-runner-mirror-git-<id8>`, which only names it.

- **The move:** the runner makes the directory before it makes the mirror, and copies docker's volume of before
  (`…-mirror-state-<id8>`) into it, once. Without room for the copy, or when it fails, the mirror starts empty and fetches
  from the githost. The old volume goes once the mirror answers that its git is ready and no container mounts it; without room it does not wait
  for the answer. The
  preparer keeps it mounted until it is made anew: recreate it after the move.
- **A reset** empties the directory. Workspaces keep what they linked. What it interrupts: "Resetting the node mirror".
- **Taking a runner off a node** removes the volume and leaves the directory.
- **After a rollback** to a runner that knows only docker's volume, the directory is out of date, and the next upgrade does
  not fill it again: reset the git mirror after that upgrade. Until the mirror is replaced then, a release may fail once.
- **One runner per host:** the path does not carry the runner's id.

## The shared image builder

The node has one BuildKit (`internal/buildplane`). The image builds of all release requests may run in it at once, so a base
image is unpacked once for the node (qits-5447).

- **Who uses it:** a release step that builds an image (qits-5338, `internal/leases/imagebuilds.go`). qits-release asks with an
  `image-build` frame before it gives the step to the step daemon of the container. Without an address the
  step uses its request's own BuildKit.
- **The networks:** the builder runs on `qits-system-runner-build-<id8>`. For a build, the runner connects the builder (which
  stays) and the container (until the build ends) to `qits-system-runner-shared-<id8>`. The container's default route must
  not move there: a connection it opens meanwhile would go silent when the build ends (qits-5521). Docker gives the route to
  the highest gateway priority, so the runner connects with `-1`. An Engine before 28 ignores that; of equal priorities it
  takes the network whose name sorts first. So `shared` must sort after `leases`, and a new network of a lease before it.
- **A builder that is not the runner's** (qits-5760): on a node that is switched on for it, qits-release has a builder of its
  own from nodes-control on the shared network, and the runner only joins the release containers to that network, by the
  same frames. So the network is made with the build network, also before any build; and a container with the label
  `qits.nodes.id` is no user of the runner's builder: it holds up neither its update nor its clean-up.
- **The frames:** `BEGIN` is answered with the address, or with why there is none
  (`OK` without an address), or `REFUSED`: wait and ask again, as for a short disk or a node mirror that is about to go.
  Asked again for a build that has not ended, it answers the address again, also during such a wait. `END` says that the
  build is over; it is written down before it is answered, and needs neither the lease nor its container. It is `OK` for a
  build the runner does not know too. A build whose `END` never comes ends with its container. The hello says
  `sharedBuilder`.
- **What stays:** what is in use, plus the latest. That is the base images a pin names, the newest release of each image, all
  layers of the builds of open release requests, and all layers of the latest build of each base image, its earlier stages too: the images of a repository of which a pin names one, unless the pin is newer. Nothing is built on a deployable image, so its layers go with its request.
  No size and no age decides; BuildKit's own clean-up is off.
- **Cache mounts** (`RUN --mount=type=cache`, such as Go's build and module caches) are the exception: every build of the
  node writes into the same one, and nothing says which files are still used. Each goes once it is a day old, unless a step
  holds it right now. The next build starts a new one (qits-5469).
- **When the rest goes:** after every build, every 6 hours, and when `GC_BUILD_CACHE` brings the pins (`keepImages`).
  Without pins the last ones count.
- **When nothing goes:** the runner has no pins, it has a build on record and no estate yet, the builder does not list its
  store, or a container the runner has no record of builds there. With pins and no build on record it cleans without an
  estate too: no open request has a layer there.
- **A short disk:** with less free than the pull reserve, no build starts (`REFUSED`, which qits-release reads as a wait) and
  the runner cleans up. It deletes nothing that is in use to make room.
- **Its memory** is the state file `shared-builds.json`: the pins, and the layers of each build, by
  `<lease>/build/<build id>`. A `<lease>/<exec id>` there is from a runner before qits-5338; it ends with its container.

## What the runner cleans up

The agent of the node cleans up its images (nodes-16). The runner does only this (qits-5496):

- **By itself:** the containers and work volumes of its own leases, and the store of its own builder (above). It removes no
  image by itself, not that of its predecessor either.
- **`GC_IMAGES`** is for a person whose disk is full (`qits targets docker gc images`), as the agent cannot be told to clean up
  now. Only a request with `"dryRun": false` removes images. qits-system also asks for a dry run every few minutes, to
  learn which images are in use: the registry's clean-up needs that answer.
- **`GC_BUILD_CACHE`** cleans the runner's own builder. The row `host` of its report stays for its readers, always with 0 bytes.
- **Not at all:** Docker's own build cache, other builders, and volumes that are not its own. `GC_VOLUMES` is refused.

## Release steps

The runner makes the release containers, but starts no step in them (qits-5338). The step daemon in the container runs the
steps and talks to qits-release itself.

- **The mirror's addresses** are in the environment of the container from the moment it is made. So the container is made only
  when the mirror is routed (qits-5510). The replacement of a mirror does not change them. After the mirror is switched on or
  off, a running container keeps the old ones until it is made again. This matters for the preparer, which runs for a long time.
- **The work volume** in the preparer is the folder `/work/<work key>`. The step daemon refuses a step while it is missing.
- **While the mirror is not routed**, or is being replaced or about to be reset, image builds and steps wait. The step daemon reads
  that from a file (see "Replacing the node mirror").
- **Memory:** a larger limit is set at once. Before a smaller one, the runner asks the docker engine, on its socket, how much memory
  the container uses that the kernel cannot take back (`internal/leases/shrink.go`, qits-4348). It does not enter the container:
  nothing runs `docker exec` in a release container except an operator's docker op. The look is the same for every kind of lease.
  The limit goes down only when 32 MiB stay free above that.
  Otherwise the container keeps its larger limit, and the inventory reports that size to qits-system. The runner tries again
  three times within seconds, then every 15 seconds, and warns once when it goes on.
  Pages that are not yet on disk count as used. The kernel writes them within about half a minute, so waiting for them alone
  is warned of only after 10 minutes. When the engine does not give the figures, as on a host with cgroup v1, the larger limit
  stays, and one warning for the node names what is missing. It comes again only after the figures had been there.
  A limit that was kept, and the first smaller one after a start of the runner, also wait until no step runs: a step may have
  started under the larger limit.
- **A new spec or mount:** the runner replaces the old container once the new image is on the node and no step runs in it. It
  looks again every 15 seconds. After 30 minutes it replaces the container all the same, with a warning (qits-5526).
- **After an update** from a runner that ran commands: a command that still runs goes on to its end, but nobody reads its
  result. Its folders `/tmp/qits-exec.<id>` and `/dev/shm/qits-exec.<id>` go with the container; nothing removes them before.

## Replacing the node mirror

A release step reads its git, artifacts and images through the node mirror and cannot resume a download. So a healthy
mirror is stopped only when no release step and no image build runs on the node (qits-5199, `internal/nodemirror/hold.go`).
This holds for a new image or configuration, and for switching the mirror off. A reset is not that patient, see the next section.

Two mirrors cannot run side by side: both write the same volumes and answer at the same addresses, which release containers
have in their environment from their start.

- **The wait:** once the new image is on the node, the runner looks every 15 seconds for a moment in which nothing runs. It
  refuses nothing meanwhile (qits-5569): steps and image builds start and use the old mirror. The exception is a part
  that is newly switched on, as the artifacts: no step and no image build starts until the mirror serves it, so also not
  during the wait.
- **Not seen by the wait:** workspaces and agents that read through the mirror. A download of theirs that runs at the swap fails.
- **The limit of the wait** is 2 hours when only the image changes (`IdleWait`), else 10 minutes (`ChangeWait`), as the old
  mirror may have a client that is gone. Measured on 2026-12-27 over 24 hours on three nodes: the longest time without an idle moment was 41
  minutes. A restart of the runner begins the wait anew. A docker that does not answer changes nothing: the next look goes on,
  and the routing stays (qits-5579).
- **When an image is pulled:** the new one, or the old one to go back to, at docker's word "no such image", then at every look
  until it is there. An error of docker's own about it, as "content digest … not found", means a damaged image once it came
  three times in a row, the first at least a minute ago (`DamagedLooks`, `DamagedFor`): it is pulled too, and again 5 minutes after the last pull
  ended (`DamagedPause`) while the error stays. A docker that is silent, busy or not reachable never starts a pull while a
  mirror stands, and begins that count anew (qits-5623).
- **A restarted runner** leaves the routing and `release-waits` as the runner before left them until it has once decided the
  routing itself (qits-5623). So the steps go on when its first looks fail beside a healthy mirror, or docker does not say how
  the mirror is; a reason left in `release-waits` ends by its own `until`. When docker says that the mirror does not serve,
  the routing goes empty and the steps wait. When no mirror is wanted, or its configuration is refused, both files go empty. New
  release containers and image builds wait for the first good look all the same, as the runner has no address to give them.
- **The hold** is for the swap alone: no release step starts, as its step daemon is told (see below), and no build of the shared
  image builder (`REFUSED`, which qits-release reads as a wait). It begins when a look finds nothing running; a second look
  follows, and what has started in between keeps its mirror and ends the hold. This hold lasts a minute at most (`SwapMax`), whatever
  docker or the runner does. After it the steps wait until the new mirror's git and artifacts are routed, and no new
  release container is made until then (qits-5510). The runner looks every 2 seconds for 90 seconds from the new mirror's start. Workspaces, agents and
  release containers go on.
- **At the limit the node is drained:** nothing new starts until what runs has ended, 10 minutes at most (`HoldMax`), and
  the mirror goes at the first look that finds nothing. So a node on which short steps follow each other loses none of them.
  What still runs after the 10 minutes loses the mirror, with a warning. A step that fails by that is reported as lost by its
  step daemon, which reads `mirror-stopped`, and qits-release runs it again.
- **A drain that ran out:** once the hold is over by the clock, as when docker took too long to say what runs, the mirror is not
  stopped any more: a step may have started. The old mirror serves on and the whole wait begins again, 2 hours or 10
  minutes, so the node works before the next drain. The same follows a drain whose stop failed (qits-5579).
- **A new image that does not serve** (`internal/nodemirror/trial.go`): one that cannot be started, or is not healthy after 90
  seconds (`TrialMax`), goes, and the old image runs again. `GC_IMAGES` keeps the old image meanwhile. If it is not on
  the node all the same, the new one stays until the old one is pulled. The new one is tried again after an hour, or at once when another image is
  wanted. The 90 seconds of one whose start docker reported as failed begin when a look finds it (qits-5579). A change
  of more than the image has no way back.
  - The old image is the one whose mirror was last seen healthy (qits-5645), so there is a way back also when that mirror is
    down or gone at the swap. It is kept in `node-mirror-served` of the state directory (`<image> <stamp>`), so also over
    a restart of the runner: one in the 90 seconds begins them anew. An image that never served is no way back. A file
    that is missing or damaged, or of another configuration, means that there is none.
  - An old image whose mirror was down at the swap, or of which a restarted runner does not know that, has 90 seconds to be
    healthy too. If it is not, the new one runs again, now for an hour, then the old one gets its next 90 seconds. After three such tries
    (`BackTries`) the old image is forgotten and the new one stays. The time in which docker says nothing does not count for it.
  - In the log: "did not serve … it is not tried again before" when the old image runs again, and "has no image that serves" each
    time it does not serve either.
- **What counts as running:** read from outside with one `docker top` for each running release container, the preparer among
  them, so it is right after a restart of the runner too (`internal/leases/steps.go`). This look enters no container.
  - A step of the container's step daemon (qits-5338): a child process of `qits-release-service step-daemon`. A container whose
    daemon waits, as at a gate, does not count, nor do zombies and processes that an ended step left behind.
  - Without a step daemon, any process but docker's init and `tail -f /dev/null`: nobody can tell a step from a leftover there.
  - A running image build lease, and a build begun by an `image-build` frame that has not ended, as long as its container
    runs on the builder's network.
  - A command that a runner from before qits-5338 started, after an update.
  - A container that docker says nothing about. The host's `ps` must know `-eo pid,ppid,stat,args`; on a host whose `ps` does
    not (busybox), each running release container counts.
  - The same look is taken right before the runner replaces a running release container, as after a changed mount: the old one
    runs on for its steps, 30 minutes at most (`StepWaitMax`, qits-5526, `internal/leases/stepwait.go`).
- **The steps of a step daemon** start without asking the runner. So the runner writes two files to the node's git routing
  volume, which each release container and preparer mounts read-only at `/run/qits-node-mirror` (qits-5518,
  `internal/nodemirror/tell.go`). The step daemon of qits-release-service reads them.
  - `release-waits`: empty, or `{"reason":"<text>","until":"<RFC 3339, UTC>"}` while no new step may start: during
    the hold, and until the new mirror is routed. It is written before the runner looks what runs, and before the mirror is
    stopped. `until` is the end of the hold by the clock, or 5 minutes ahead while no mirror serves. So a runner that died
    stops no step for good.
  - `mirror-stopped`: the time just before the mirror was last stopped (RFC 3339 with nanoseconds, UTC).
  - A write that fails is logged and delays the replacement by its own docker calls only, each 30 seconds at most.
  - A container that was made before the mount came runs on without it.
- **At once:** the first start of a mirror, and the replacement of one that is not healthy.
- **To see it:** the log says when the wait begins, what for, and how long it took. "release steps no longer wait for its node
  mirror, 21s after they were told to" comes when `release-waits` was emptied: the time since a reason was first written
  there, or until its `until` if that came first. The `nodeMirror` health check has
  `replacement` (`since`, `until`, `waits`) during the wait, where `until` is its limit, `hold` during a hold, and `failedImage` (`image`, `until`, `why`).

## Resetting the node mirror

A reset of the git mirror, the artifacts cache or the image cache does not wait for releases: it interrupts them, and they
start again by themselves (qits-5511, `internal/nodemirror/hold.go`, `internal/leases/interrupt.go`).

- **Interrupted:** containers of release leases, the preparer among them, that mount the git directory or run a step. The
  lease stays, reported `STARTING`; its container is removed and made anew after the reset. qits-release finds the steps
  lost and runs them again. That costs each of them one of its three attempts.
- **Never interrupted:** everything else that mounts the volume: a workspace of any kind, a release container that has exited
  or is not in the estate, a container the runner does not know. The reset waits for its end, without a limit, and touches
  nothing meanwhile; releases go on. It waits the same way for a running step in a release container that is not in the
  estate, and for the image of an interrupted container's successor, so the node is never without a preparer for a pull.
- **Ends first, for 60 minutes at most** (`ResetMax`): an image build, in its request's container, on the shared builder or as an
  image build lease, and the push of a release image. When it is cut off, a person may have to rerun the publish phase. A build ends after an
  hour at the latest. Releases go on meanwhile, but for the last 10 minutes.
- **Ends first, for 10 minutes at most:** a step that stages or publishes artifacts, an image build that begins, and what docker
  does not tell.
- **How it knows them:** by the script in the step's command line, from the same `docker top` as above. The words it looks for
  (`personWords`, `publishWords` in `internal/leases/steps.go`) are those of qits-release's scripts and must change with them.
  An image build in a request's container counts whether it is for a release or only a check: its environment, which says
  which, is not in the command line.
- **The hold:** from the last wait on, which is at most 10 minutes before the interruption, until the reset is done, no
  release step starts and no release container is made. So none comes between the end of the old ones and the reset.
- **Without a running mirror** only what mounts the git directory is interrupted.
- **A runner that is replaced in the middle:** the next one looks anew. A removal that had begun is in the state file
  `lease-replacements`, and is finished.
- **If the reset itself fails,** as when docker does not remove the volume, it is tried again every 15 seconds for 10 minutes
  while the releases wait. Then they go on, and it is not tried for an hour, or until a person asks for a new one.
- **Step daemons** are told of the hold by `release-waits`, as for a replacement. One that does not read it yet may start a step
  in an idle container after the last look, which can fail when a cache is reset.
- **If the containers do not go** within 11 minutes, it is the same, and the ones that have not begun to go stay.
- **To see it:** the `nodeMirror` health check has `resetWaits`, for each of `git`, `artifacts` and `images` that is not done:
  `generation`, `since` and `waits`, the reason. The log says each reason once.

## A node mirror that the agent of nodes-control runs

The agent of nodes-control can run the mirror of a node in this runner's place (nodes-18, `internal/nodemirror/guest.go`):
the same container name, addresses and kept data. The switch is per node, in nodes-control (its `docs/contract.md`, "The
mirror of a node", has the steps), and off by default. The two agree by Docker's objects alone, so a restart of either changes nothing:

| Object | Made by | Says |
| --- | --- | --- |
| a container with the label `qits.nodes.mirror`, named `qits-system-runner-mirror-<id8>`, or that with `-next` or `-before` | the agent | the agent has the mirror, or wants it |
| the volume `qits-system-runner-mirror-guest-<id8>`, labels `qits.system.runner.version` and `qits.nodes.mirror.claim` (a container's ID) | the runner | the runner of this version leaves the mirror to that claim |
| the volume `qits-system-runner-mirror-hold-<id8>`, label `qits.nodes.mirror.until` | the agent | the mirror is replaced now: no image build begins until then |

- **While the agent has it,** the runner makes, starts, stops, replaces and resets no mirror, and writes neither `release-waits`
  nor `mirror-stopped`: the agent does. The runner sees to the networks whose gateways the mirror binds, and keeps the image it would
  run itself on the node.
- **`gitconfig` and `artifacts.env`** are the agent's as well once its container has the label `qits.nodes.mirror.routes` (nodes-80), as it
  empties them before it stops the mirror. The runner then only routes its own leases, and writes both anew when it has the mirror back.
  With an agent from before, whose container has no such label, it goes on writing them.
- **Before it makes way,** it ends a hold or a swap of its own that has begun. A wait for an idle moment is given up.
- **The way back:** once no container of the agent is there, the next look (15 seconds at most) starts the runner's mirror on the same data.
- **A reset** asked of this runner waits, with the reason in `resetWaits`, and is done when it has the mirror back.
- **When docker does not say** whose the mirror is, nothing is changed.
- **A decommission** leaves the agent's mirror and its data, but takes the networks, and with them the addresses. The agent makes both
  again with the same ones within seconds, since nodes-80.
- **An older runner** leaves the agent's container alone, as one that is not its own, but routes nothing to it: its releases wait. Switch
  the node back before you put an older runner there.
- **To see it:** the `nodeMirror` health check has `manager: agent`.

## The update of nodes-agent

The runner keeps the agent of the network `nodes` current on its node (qits-5018, `internal/edge/nodesagent*.go`), beside
its older duty, qits-node-tunnel. Every 5 minutes it asks the nodes' control service, at `https://nodes.<domain>`.

- **When:** only when the agent's *build* changes. A release that does not change the agent has the same build and
  restarts nothing. The control service lets one node after the other, the platform host last, and stops at the first
  failure (`docs/contract.md`, section 12, of nodes-control-goservice).
- **How:** a privileged helper of the runner's own image checks the program against its SHA-256, swaps it with its systemd
  unit and restarts it. When it does not stay up for 10 seconds, the old ones are put back. When that is not possible,
  the reason that the control service shows says so.
- **The proof (qits-5502):** the update counts only when systemd has not restarted the new agent within 90 seconds of its
  start (`NRestarts`; by its process ID where systemd does not count). The runner looks every 10 seconds, and puts the old
  program and unit back together otherwise. It tells the control service of the new build only after that, so the next node
  waits. This needs no network. A good update takes about 100 seconds. One log line then says how long the proof took, and
  `MainPID` and `NRestarts` before and after it.
  - The 90 seconds begin anew when a person restarts the agent, after a boot, and when 70 seconds or more lie between two
    looks, as when a laptop slept or the runner was replaced. The next runner goes on with a proof that this one began. A
    restart in such a gap does not count; an agent with a fault is restarted again.
  - **An agent that ends itself counts as a fault too,** as when an admin changes its memory limit within the 90 seconds. It
    exits with 1 then, as it does for each error, so systemd's result does not tell the two apart. The old one comes back, and
    `qits nodes update retry` tries the new one again. So change no memory limit of a node during its update.
  - Changes of qits-node-tunnel wait meanwhile; no other work of the runner does.
- **Cut off in the middle:** a crash of the runner does not end the helper. When the helper itself is ended, `nodes-agent.swap`
  beside the program tells the next round, which puts the old pair back and tries again. Until then the new program may be
  there with the old unit, never the old program with the new unit, whose watchdog would end it.
- **Not reported:** when the new agent stays up but does not reach the control service, the old one is put back after 2
  minutes, but only if the one before did reach it, and only if this runner reached it all that time. An outage of the
  service puts nothing back.
- **A failed update** is not tried again until an admin says so (`POST /nodes/api/agent-rollout/retry`) or another build
  is released. One that the admin skipped (`{ "skip": true }`) gets it again by itself, after all other nodes. It is kept in `nodes-agent/state.json` of the state volume, so a new runner knows of it.
- **Left alone:** a machine without the agent, which the runner never joins, and an agent that somebody stopped. The
  agent's keys and state are neither read nor written. The decommission leaves the agent on the machine.
- **The tunnel first:** nothing of the agent changes while qits-node-tunnel changes, nor for 5 minutes after.

The same program runs the agent's service for containers, `nodes-agent-docker.service`, whose unit the new program prints
(`nodes-agent unit docker`). Once the new agent is up, the runner installs that unit where it is missing and keeps it
current where it is there. What was there before is kept beside it, as `nodes-agent-docker.service.old`, or
`nodes-agent-docker.service.absent` when there was none. It starts the service only when it was missing or running: one
that a person stopped stays stopped. When the service does not stay up, the new agent stays: the runner takes the new unit off again, or puts the old
one back, and says so in its log. When the agent itself is put back, its service for containers is put back with it.

## What an admin may ask of the machine

Two fixed modes of the same privileged helper, for the trials of the shared networks (nodes-15). qits-system asks for them with the docker frame, only when the Hello says
`nodeModes`, and keeps who asked and why.

- **`TUNNEL_PAUSE`** with `minutes`, 1 to 15: takes qits-node-tunnel away. First a timer of the machine's systemd that starts it again (`qits-node-tunnel-back`), and only
  when that one waits, the stop, 5 seconds later. So it comes back without the runner and without the network, and after a restart of the machine because it is enabled.
  It is refused while a pause runs, and when the tunnel is not enabled and running, and it begins at most a minute after the runner was asked. Nothing installs or updates the tunnel or
  nodes-agent until the tunnel is back. Deleting the target ends the pause for good.
- **`USE_OFF`**: `nodes-agent use off`, which takes away only the routes that the agent has set for shared networks.

Neither waits. A pause is refused with "try again" while the runner changes the tunnel or goes through its round of nodes-agent, which can take 10 minutes. `USE_OFF` is the
emergency way: it is refused only for the seconds in which the helper itself changes nodes-agent, not while the runner watches the new one. qits-system allows a pause only in a maintenance window and without
releases on the target, as an offline target loses those.

## Contracts

`pacts/` holds one consumer pact per qits service the runner calls over HTTP: qits-system
(registration), qits-idp (its token), qits-observability (the log export), qits-egress (the claude
login), qits-network-access (the node's tunnel) and nodes-control (the update of nodes-agent). `internal/contracts` writes them through the
runner's real clients from the providers' golden masters:

    QITS_GOLDEN_UPDATE=true CGO_ENABLED=1 go test ./internal/contracts -run TestOwnPacts

The release's "Pacts (go)" automation does the same and commits the result; the release publishes
them for `contracts.pacts` in `.config/qits/release.yml`, and the providers' builds verify those of
the runner versions on the targets. A new outbound call without a pact fails
`TestEveryCallHasAPact`. The websocket's frames are no pact: qits-system-golib's golden frames hold
this side's codec (internal/session, internal/dispatch). The registry is dockerd's to call: the
runner only runs `docker pull`.

## Running

The install script (`qits-system-goservice internal/runner/runner-install.sh.tmpl`)
is the contract: the docker socket, the state volume
`qits-system-runner-state-<id8>` at `/var/lib/qits-system-runner` (holding
`client.json`, `node-volumes.json`, `heartbeat`), `/sys/fs/cgroup` at
`/qits/host-cgroup`, and `QITS_SYSTEM_RUNNER_{ID,SLOTS,URL,REGISTRATION_TOKEN}`
plus tuning. `qits-system-runner health` answers from the heartbeat file, for
whoever wants to gate on it; the image has no HEALTHCHECK, as the Java one had none.

Self-update (`QITS_SYSTEM_RUNNER_SELF_UPDATE`, on unless the runner is
deployer-managed): the Hello says `pullsBeforeDrain`. On an Upgrade to another
version the runner pulls the image while it still serves; once the pull worked
it sends `upgradeReady{version}` (qits-system stops giving it work) and drains,
waits for its domain to be quiescent and starts its successor. A failed pull
leaves it serving and retries, 30 s doubling to 10 min. An Upgrade to its own
version calls a rollover off until its successor is starting (qits-4786).

Exit codes: 0 orderly (retired, decommissioned, credentials revoked),
2 misconfigured, 3 qits-system unreachable at registration, 4 capability
version mismatch, 5 registration refused, 6 client.json or the registration
answer unusable.
