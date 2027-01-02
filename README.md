# alice-core

Reusable Go library extracted from [Alice](https://github.com/chimerakang/alice) — the AI coding agent that wraps Claude Code CLI as a Telegram bot.

`alice-core` provides the full agent execution stack as an importable module so other projects can embed Claude Code as an AI coding agent without any Telegram or dashboard dependencies.

## Packages

| Package | Description |
|---------|-------------|
| `client/` | `CLIClient` wrapping the `claude` CLI subprocess, `EnhancedCLIClient` with file attachment support, `Client` interface |
| `agent/` | `Agent` struct with `Run`/`Abort`/`Reset`, dynamic model routing, sticky sessions, `ToolLogger`, `DecisionLogger`, injected dependency interfaces |
| `memory/` | `UnifiedMemoryResolver` — context bridge across model/session switches, `ProjectStaticHintSource` reading CLAUDE.md, `TaskSource` interface for orchestrator task history |
| `git/` | `GitInfo` (branch, commit hash, dirty state) with 30-second TTL cache |
| `storage/` | `SQLiteStorage` implementing `StorageBackend` (tool executions, decision logs, runtime events) + unified task store |
| `chat/` | `ChatContext` and its lifecycle, native session policy, `ExecutionLifecycle`, error recovery policy. No orchestrator dependency |
| `errorclass/` | Classifies error text as rate limit, overload, network reset, timeout, EOF, context overflow, or killed |
| `ghissue/` | GitHub issues via the `gh` CLI: fetch, checklist parsing and write-back, comments, labels, issue lifecycle FSM |
| `fleet/` | Command layer for running agents across projects: project registry, task model and lifecycle state machine, append-only task event log, a `Runner` (one agent per task in its own worktree), a `Verifier` (acceptance by exit code), a `Scheduler` (queue and concurrency limits), a `Deliverer` (commit, push, pull request, approval), a `Reclaimer` (removes finished checkouts when nothing is lost), a `Watcher` (zero-token supervision with a durable wake queue), and the operating surface: `Commander` (audited commands and queries), `Bus` (resumable event stream) and `Notifier` (normal / quiet / afk) |
| `worktree/` | Per-task git worktrees: create, attach, list, prune, and removal that refuses uncommitted work |
| `verify/` | Acceptance checks judged by exit code: `Step` interface, shell-command steps, `go build` / `tsc` / `jq` steps, path deny-list guard |
| `engine/` | `DirectEngine` (one agent run), execution interfaces, runtime event types. Re-exports `chat` types for compatibility |
| `hermes/` | Task state types, tool hooks, prompt builder. The planner/executor and its task store were removed; use `fleet` |
| `issueops/` | GitHub issue workflow over orchestrator-neutral `WorkItem`s: checklist mapping, evidence, guarded sync and close |
| `process/` | External command runner (`RunOutput`, `Command`) |

## Requirements

- Go 1.24+
- `claude` CLI installed and authenticated (`claude auth`)

## Installation

```bash
go get github.com/chimerakang/alice-core
```

## Quick Start

```go
package main

import (
    "fmt"

    "github.com/chimerakang/alice-core/agent"
    "github.com/chimerakang/alice-core/client"
    "github.com/chimerakang/alice-core/storage"
)

func main() {
    // SQLite storage (optional — pass nil Options to skip persistence)
    store, err := storage.NewSQLiteStorage("./data/alice.db")
    if err != nil {
        panic(err)
    }
    defer store.Close()

    // Claude CLI client
    cli := client.NewCLIClient("claude-sonnet-4-6")

    // Create agent for a project directory
    ag := agent.NewAgentWithOptions(cli, "/path/to/project", 1, 0, agent.Options{
        Storage: store,
    })

    // Run a task — onUpdate receives streaming progress messages
    result, err := ag.Run("重構這個函式，加上錯誤處理", func(msg string, silent bool) {
        if !silent {
            fmt.Println(msg)
        }
    })
    if err != nil {
        panic(err)
    }
    fmt.Println(result)
}
```

## Dependency Injection

All external concerns are injected via `agent.Options`. Nil values fall back to safe no-ops.

```go
ag := agent.NewAgentWithOptions(cli, projectDir, channelID, topicID, agent.Options{
    Storage:         store,          // agent.StorageBackend — persist tool/decision logs
    Events:          myHub,          // agent.EventSink — broadcast to WebSocket / UI
    Metrics:         myPrometheus,   // agent.MetricsRecorder — record latency/token metrics
    PIIFilter:       myFilter,       // agent.PIIFilter — scrub sensitive data before logging
    Skills:          mySkillMatcher, // agent.SkillMatcher — auto-inject relevant skill prompts
    DecisionLogSize: 100,
    ToolLogSize:     200,
})
```

### Implementing an interface

```go
// Example: minimal EventSink that logs to stdout
type StdoutSink struct{}

func (s *StdoutSink) OnToolEvent(eventType string, exec agent.ToolExecution) {
    fmt.Printf("[tool] %s %s\n", eventType, exec.ToolName)
}

func (s *StdoutSink) OnDecisionEvent(decision agent.DecisionLog) {
    fmt.Printf("[decision] %s success=%v\n", decision.Model, decision.Outcome.Success)
}
```

## Model Routing

The agent selects models automatically based on message content using `DefaultModelRoutes()`. You can override at any time:

```go
// Force a specific model for the next run
ag.SetModelOverride("claude-opus-4-7")

// Enable two-phase plan/execute
ag.SetPlanMode(true, "claude-opus-4-7", "claude-sonnet-4-6")

// Apply sticky-session routing from config
ag.SetRoutingConfig(agent.ModelRoutingConfig{
    EnableDynamicRouting: true,
    StickySession:        true,
    SessionIdleTimeoutMin: 60,
})
```

## Fleet (multi-project task tracking)

`fleet` records which repositories are under management and every task dispatched to them. One task is one agent run from start to finish; nothing is decomposed.

```go
import (
    "github.com/chimerakang/alice-core/fleet"
    "github.com/chimerakang/alice-core/worktree"
)

store, err := fleet.OpenStore("./data/alice.db") // or fleet.NewStore(db) to share a *sql.DB
defer store.Close()

// Register a repository. Remote and default branch are read from it.
project, err := store.RegisterProject(ctx, fleet.Project{
    RepoPath:       "/path/to/project",
    TrustMode:      fleet.TrustLocalOnly, // or TrustDirectPR, TrustNoMistakes
    VerifyCommands: []string{"go build ./...", "go test ./..."},
})

// Dispatch a task and give it an isolated checkout.
task, err := store.CreateTask(ctx, fleet.NewTask{ProjectID: project.ID, Goal: "修好不穩定的登入測試"})
path, _ := worktree.Layout{Root: "./data/worktrees"}.Path(project.ID, task.ID)
branch := project.BranchName(task.ID)
_, err = worktree.Create(ctx, project.RepoPath, path, branch, project.DefaultBranch)
err = store.SetWorkspace(ctx, task.ID, branch, path)

// Every status change is validated and written to the task's event log.
task, err = store.Transition(ctx, task.ID, fleet.StatusRunning, "slot free")
```

`fleet.Runner` runs a task's agent to the end of one turn and leaves the task in the status that describes how it ended:

```go
runner := &fleet.Runner{
    Store:      store,
    Worktrees:  worktree.Layout{Root: "./data/worktrees"}, // AddTimeout bounds `git worktree add`; 10 minutes when unset
    ReportRoot: "./data/reports", // scout reports land here
}
res, err := runner.Run(ctx, task.ID, fleet.RunOptions{}) // blocks; creates the worktree if needed
// res.Outcome: finished | needs_decision | failed | cancelled

runner.Interrupt(task.ID, "wrong approach")                              // stop, keep the session
runner.Run(ctx, task.ID, fleet.RunOptions{Instruction: "try it this way"}) // resume with instructions
runner.Cancel(task.ID, "not needed")                                     // interrupt, then kill after StopGrace
```

A `ShapeScout` task gets only read-only tools; its final message is saved as `report.md`.

`fleet.Scheduler` drains the queue within the concurrency limits and carries each task through run and verification:

```go
sched := &fleet.Scheduler{Store: store, Runner: runner, MaxConcurrent: 2}
go sched.Run(ctx) // starts queued tasks as slots open; stops their agents when ctx ends

store.CreateTask(ctx, fleet.NewTask{ProjectID: project.ID, Goal: "...", Priority: 5})
sched.Kick() // look at the queue now instead of at the next poll
```

A new task's branch starts from the project's target branch as the remote has it: the runner fetches that one branch first (no local branch moves, no tags), then compares the local branch with its remote-tracking one. Behind, the remote one is used; ahead, the local one, which keeps unpushed commits; diverged, the local one in `local-only` mode and the remote one otherwise. A failed fetch does not stop the task: it starts from the refs the repository has. The choice is recorded on the task as a `workspace.base` event (ref, commit, relation, whether the fetch worked). `Runner.NoBaseFetch` skips the fetch and `Runner.BaseFetchTimeout` bounds it. A project with no remote starts from its local branch, as before.

A project runs `MaxConcurrent` tasks at once, but a task that has finished and waits on the owner holds no slot, so the next one starts from the default branch without the first one's work. Set `Project.Serial` to make the project's ship tasks wait for each other's result: while one is `review_ready` or `needs_decision`, no queued ship task of that project starts. It is off by default, and a scout neither holds nor waits. `Store.SerialHold` says which task a queued one waits on.

A task that should exist but not start yet, because it waits for another issue say, is created held. It has an ID, a history and a reason with structured data, but the scheduler leaves it alone until the application releases it:

```go
task, created, err := store.CreateHeldTask(ctx, newTask, fleet.Hold{Reason: "waiting on #309", Data: blockers}) // created is false if the issue already has an unfinished task
store.UpdateHold(ctx, task.ID, fleet.Hold{Reason: "waiting on #310", Data: blockers})
store.ReleaseTask(ctx, task.ID, fleet.Release{Goal: &goal}) // one caller succeeds; the others get ErrNotHeld
```

`Commander.Hold` and `Commander.Release` do the same with an audit entry. See [docs/fleet-held-tasks.md](docs/fleet-held-tasks.md) for the rules, and for moving over from a status of your own.

In `direct-pr` mode a task is done once its pull request is open, so a serial project's next task starts before that pull request merges unless `Deliverer.DirectPRDoneOnMerge` is set (see below).

After the agent finishes, `fleet.Verifier` runs the project's `VerifyCommands` in the task's worktree and judges by exit code alone. A failure is sent back to the same agent session with the failing command and its output, up to `MaxRetries` times, then the task becomes `needs_decision`. A scout is checked for a non-empty report and an untouched checkout. Every check is stored in `fleet_verifications`.

#### Per-project environment

By default an agent inherits the host process's environment (minus the variables Claude Code uses to detect nesting), and verify commands inherit it unchanged. To run a project's tasks with another `PATH` or other variables, give the runner an `Environments`:

```go
envs := fleet.NewEnvironments(func(ctx context.Context, p fleet.Project, t fleet.Task, base []string) ([]string, error) {
    dirs, err := toolDirs(ctx, p.ID) // your own settings
    if err != nil {
        return nil, err // the task stops with this as its reason
    }
    if len(dirs) == 0 {
        return base, nil // nothing configured for this project
    }
    path := strings.Join(append(dirs, os.Getenv("PATH")), string(os.PathListSeparator))
    return append(base, "PATH="+path), nil // the last entry for a name wins
})
runner.Environments = envs
verifier.Environments = envs // a Scheduler fills this in when it is nil
```

- **What to return.** The complete environment. `base` is what the agent would get without the function, so a small change is `base` plus entries. Returning an empty list or a malformed entry is an error.
- **One environment per run.** The function is called at the start of every agent run, including follow-ups and retries, and the verification after that run reuses the result. A changed setting therefore takes effect at the next run. Only when that result is gone (`Verify` called after a restart, say) is the function asked again.
- **Cleaning.** alice-core removes the nesting-detection variables from whatever is returned and sets its own switches (`ALICE_SKIP_HOOKS`) last. With `Environments` set, verify commands get this cleaned environment too, even for a project that returns `base`.
- **Failure.** If the environment cannot be prepared before an agent run, no agent starts and the task is `failed`. If it happens before verification, no check runs and the task is `needs_decision`, which keeps the work and session. Neither falls back to the host's environment. Return a `*fleet.MissingCredentialError` for something the owner has to supply: the task is then `needs_decision` in both cases, with a reason that starts with `missing credential: `.
- **Backends.** Claude and Codex Scouts are both started with it. Codex decides by its own `shell_environment_policy` which variables its shell commands see. A Scout's acceptance checks are made by Fleet itself and run no project command, so it does not apply to them, nor to Fleet's own `git` and `gh` calls or the Codex quota probe, which belongs to no project.
- **Finding the agent.** The agent binary is looked up in the host's `PATH`, not the project's. Set `Runner.Binary` to a path if the host cannot find it.
- **What is recorded.** Each preparation writes an `environment.prepared` event: `for` (`agent` or `verify`), `applied`, and the names of variables `set` and `removed`. Values are never written. An error returned by the function is stored as the task's reason, so keep values out of it. Output that an agent or a verify command prints is recorded as always: a command that prints a variable puts its value in the record.

**Secrets.** Filtering is the embedding application's job, inside this function: alice-core passes on what it returns and cannot tell a secret from any other value. Without containment `base` is the host's environment and may hold the host's secrets, and a secret added for a verify command also reaches the agent. Set a `Containment` (see [Keeping ship tasks contained](#keeping-ship-tasks-contained)) and `base` for a ship task becomes a short list instead, which the same function then adjusts. Environment variables are only half of it: an agent that is not contained can read files such as the host's `config.json` or use a logged-in `gh`.

A verified ship task is then delivered as far as its trust mode allows. Set `Scheduler.Deliverer` to have this happen automatically:

| Trust mode | After verification | `Deliverer.Approve` |
|---|---|---|
| `local-only` | work committed on its branch; nothing pushed; task waits | fast-forwards the default branch |
| `direct-pr` | branch pushed, pull request opened, task done | not applicable |
| `no-mistakes` | branch pushed, pull request opened, task waits | merges the pull request |

Set `Deliverer.DirectPRDoneOnMerge` to make done mean merged in `direct-pr` mode: the task then waits as `review_ready` with its pull request open until `Approve` or `Merge` merges it, or until it is merged on GitHub and the `Reconciler` notices. A pull request closed without merging sends the task to `needs_decision`.

A pull request is merged only after its checks on GitHub have finished and passed, or when it has none. While a check is still running or has failed, `Approve` and `Merge` leave the pull request and the task as they are and return a `*fleet.PullRequestChecksError`. It lists the names in `Pending` and `Failed`, matches `fleet.ErrChecksPending` and `fleet.ErrChecksFailed` with `errors.Is`, and the caller renders it for the user. A check that cannot be read also blocks the merge. Passing `VerifyCommands` locally does not show that CI will pass. A project can turn this off with `Project.SkipMergeChecks`.

History is never rewritten: a plain push, then a fast-forward or a merge commit. A task that changed nothing, or whose changes include a secret file (`.env`, `*.pem`, `*.key`, SSH keys), is stopped and handed to the owner instead.

`Runner.Budget` sets spending limits on tokens, cost and unpriced tokens in three scopes: one task's lifetime total, one project's day, and the whole fleet's day. A project can carry its own `Budget` to override the first two, and a single task can be dispatched with its own total (`DispatchRequest.Budget`), which replaces the per-task limit for that task. `Limit.UnpricedTokens` caps the tokens used without a reported cost (a backend that reports token counts and no amount, such as a Codex scout on a subscription); a cost limit cannot see that usage, because its amount is zero. Limits are enforced only when `Runner.Budget` is set; an empty `&fleet.Budget{}` is enough for per-task and per-project ones. Usage is known when an agent's turn ends, so a limit takes effect at the next boundary: no new run starts past it (`RunOptions.IgnoreBudget` is the owner's override), queued tasks wait, and when a daily limit is reached the runs already going are interrupted with their sessions kept.

`fleet.IssueTracker` dispatches tasks from GitHub issues and keeps each issue informed:

```go
tracker := &fleet.IssueTracker{Store: store}
sched.Issues = tracker

task, err := tracker.Dispatch(ctx, project.ID, 42, fleet.DispatchOptions{}) // goal built from the issue and its open checklist
```

The issue gets a comment when work starts and when it ends. A checklist item is ticked only when the agent declared it complete *and* the task passed verification with at least one real check; neither alone is enough.

`fleet.Watcher` supervises without calling a model. It turns status changes into wakes (review ready, completed, failed, question, decision needed), reports running tasks that have gone quiet or over budget, and keeps each task's `Liveness` honest: with no evidence either way it is `unknown`, never `idle`. Wakes are durable: read them with `Store.PendingWakes` and acknowledge each with `Store.ConsumeWake` once it has been acted on.

`fleet.Reconciler` keeps tasks that are waiting on the owner in step with GitHub, also without calling a model. Work often continues outside the fleet, and a task whose question has already been answered there should not sit in the inbox:

```go
rec := &fleet.Reconciler{Store: store} // Interval defaults to 10 minutes
go rec.Run(ctx)
```

| What happened on GitHub | A `review_ready` task | A `needs_decision` task |
|---|---|---|
| its pull request was merged | `done` | `done` |
| its pull request was closed without merging, its issue still open (or it has none) | `needs_decision` | unchanged |
| its pull request was closed without merging, and its issue was closed | `cancelled` | `cancelled` |
| no open pull request, and its issue was closed | `cancelled` | `cancelled` |

Held, queued, running and verifying tasks are never touched, nor is any checkout or branch. When GitHub cannot be reached nothing changes. Each change is written to the task's event log as `reconcile.applied`.

`Scheduler.Run` begins with `Runner.Recover`, which reconciles stored state with reality after a crash or restart: a task stored as running with no process behind it is marked dead and moved to `needs_decision` with its session intact, an agent process that outlived the host is stopped, and checkouts that no unfinished task owns are reported (never deleted) with their size and, in `KeepReason`, what stands in the way of reclaiming them. Set `Scheduler.OnRecovery` to receive the report.

#### Reclaiming checkouts

`fleet.Reclaimer` removes the checkouts of tasks that have ended. It is off until the application turns it on:

```go
sched.Reclaimer = &fleet.Reclaimer{
    Policy: fleet.ReclaimPolicy{
        Automatic: true,                // passes run with Scheduler.Run: at start, then every Interval (6 hours)
        Done:      7 * 24 * time.Hour,  // the defaults, written out; negative means never
        LocalOnlyDone: 14 * 24 * time.Hour, // keep it in step with how long you check for a push
        Cancelled: 14 * 24 * time.Hour,
        Failed:    14 * 24 * time.Hour,
    },
    OnReclaim: func(r fleet.ReclaimReport) { /* log r.Removed(), r.Kept(), r.FreedBytes() */ },
}

preview, err := cmd.PreviewReclaim(ctx, fleet.ReclaimRequest{})  // every checkout with size, action and reason; changes nothing
report, err := cmd.Reclaim(ctx, me, fleet.ReclaimRequest{ProjectID: "app"}) // or TaskID; works without Automatic
```

`ReclaimRequest.IgnoreRetention` waives the retention period and nothing else. A checkout is removed only when its task is done, cancelled or failed and nothing is working on it, it has no uncommitted or untracked changes, its commit is on a local or remote-tracking branch, and a failed task still has the branch a retry would start from. Ignored files do not count: they are deleted with the checkout, so a file such as an ignored `.env` goes too. Anything else is kept for as long as that holds, and reported with its reason and size. Checkouts of unfinished tasks are never touched.

Only the checkout is removed, with `git worktree remove`; the branch stays and a retried task gets a new checkout of it. What an interrupted `git worktree add` left behind (`locked initializing`) is recognised and removed as well, unless it holds a file that git did not put there. If the task never recorded its branch, the empty branch that attempt made goes with it, because it would block a retry. Removals are written to the task's event log as `worktree.reclaimed`, and a checkout kept past its period as `worktree.kept`.

### Operating the fleet

`fleet.Commander` is the single entry point for a chat bot, a web handler or a script. Every command names who gave it and is written to the audit log, refusals included.

```go
cmd := &fleet.Commander{Store: store, Scheduler: sched}
me := fleet.Actor{ID: "ck", Via: "telegram"}

task, err := cmd.Dispatch(ctx, me, fleet.DispatchRequest{ProjectID: "app", Goal: "修好登入測試"})
task, err = cmd.Dispatch(ctx, me, fleet.DispatchRequest{ProjectID: "app", Issue: 42})

cmd.Reply(ctx, me, fleet.ReplyRequest{TaskID: task.ID, Text: "用方案 B"}) // answers in the background
cmd.Approve(ctx, me, task.ID)  // land a review_ready task
cmd.Merge(ctx, me, task.ID)    // also merges the PR of a finished direct-pr task
cmd.Cancel(ctx, me, task.ID, "")
cmd.Retry(ctx, me, task.ID)
cmd.Pass(ctx, me, task.ID)     // wave a needs_decision task through to review
cmd.Reclaim(ctx, me, fleet.ReclaimRequest{TaskID: task.ID}) // remove an ended task's checkout if nothing is lost
cmd.Discard(ctx, me, task.ID)  // cancel and remove the checkout; the branch is kept
                               // a task that failed before recording a checkout: what the attempt left is removed, branch included

diff, err := cmd.TaskDiff(ctx, task.ID)                     // committed and uncommitted work
events, next, more, err := cmd.TaskEvents(ctx, task.ID, 0, 50) // paged history
digest, err := cmd.Digest(ctx)                              // counts and today's usage per project
```

`fleet.Bus` streams events as they are stored. It is a tail on the durable event log, so a subscriber that reconnects with the last event ID it saw misses nothing and repeats nothing:

```go
bus := &fleet.Bus{Store: store}
events, err := bus.Subscribe(ctx, fleet.EventFilter{Types: fleet.LifecycleEvents, AfterID: lastSeen})
go bus.ForwardTools(ctx, myEventSink, fleet.EventFilter{}) // feeds an agent.EventSink
```

`fleet.Notifier` turns the wake queue into messages for the owner, merging everything pending about a task into one message and never messaging about a task more often than `MinInterval`. Three modes: `normal` delivers everything; `quiet` delivers only what cannot move without the owner and holds the rest; `afk` delivers nothing, acts only within an explicit grant (`approve`, `resume`, optionally limited to projects) that must carry an expiry, and hands over a summary on return or when the grant lapses.

```go
notifier := &fleet.Notifier{Store: store, Commander: cmd, User: "ck", Deliver: sendToTelegram}
go notifier.Run(ctx)

notifier.SetMode(ctx, fleet.NotifyAFK, &fleet.AFKGrant{
    Actions:   []fleet.AFKAction{fleet.AFKApprove},
    Projects:  []string{"app"},
    ExpiresAt: time.Now().Add(8 * time.Hour),
})
summary, err := notifier.Back(ctx) // what was handled and what was held
```

### Keeping ship tasks contained

A ship agent has full tools, so a worktree alone does not stop it from acting as the owner. A `Containment` runs the agent, and the project's verify commands, which run the agent's code, under macOS `sandbox-exec` with an environment built from a list:

```go
runner.Containment = &fleet.Containment{ // a Scheduler gives the Verifier the same one
    StateRoot:      "/path/data/fleet-state",                     // not inside the worktree root, nor around it
    TaskEnv:        []string{"GH_TOKEN=APP_GITHUB_READ_TOKEN"},   // optional, for every task; a read-only token
    DenyRead:       []string{"/path/config.json*", "/path/.env*", "/path/data/app.db*"},
    DenyLocalPorts: []int{8082},                                  // the application's own API
    SeedFiles:      []string{"~/.claude/CLAUDE.md"},              // copied for the agent, which cannot read ~/.claude
    Issues:         fleet.GitHubIssues{},                         // gives the agent a snapshot of its issue
}
runner.Suspects, err = fleet.NewSuspectMatcher(rules) // nil uses DefaultSuspectRules; an invalid pattern is an error

cmd.UpdateProject(ctx, me, "app", "task environment", func(p *fleet.Project) error {
    p.TaskEnv = []string{"STRIPE_TEST_KEY", "DB_URL=APP_TEST_DB_URL"} // NAME or NAME=HOST_NAME; names are stored, values are not
    return nil
})
```

**Before deploying**

1. Set `CLAUDE_CODE_OAUTH_TOKEN` (from `claude setup-token`) or `ANTHROPIC_API_KEY` in the host process's environment. The sandbox has no keychain. Without either, every ship task stops at `needs_decision` with `missing credential: ...`.
2. List in `DenyRead` every file of your application that holds a secret, its database and its logs included. Common credential locations (`DefaultDenyRead`) and `.env` files outside the checkout are already refused.
3. Install the agent CLI outside `~/.claude`, `~/.config` and `~/Library/Application Support`, which a task cannot read.
4. Use macOS, and do not run the host inside another sandbox: they do not nest.
5. Do not rely on client-side git hooks for delivery. Git LFS uploads its objects from a `pre-push` hook, for one, and that will not run.
6. A ship task already in progress continues in a new session, with its original goal and the work in its checkout, because its old session is in `~/.claude`.

**What holds**

- Writes go to the checkout, the task's own directory under `StateRoot`, the project's cache directory there, and `ExtraWrite`. All of the owner's `.git` is read-only: objects, refs, config, hooks, and the files git keeps there for the checkout.
- The task works in a git repository of its own, in its state directory, which borrows the owner's objects read-only. The checkout's `.git` file, which the task cannot change, points there only while the agent or a verify command runs. `commit`, `stash`, `rebase`, `gc` and the rest work as usual and touch nothing of the owner's.
- Delivery takes only the commits of the task's branch from there. Git checks every object and that none is missing, in a directory the task cannot write, before anything enters the owner's object store. Uncommitted files are then committed by Fleet as before. If the task's `HEAD` is not its own branch, a merge, rebase, cherry-pick or revert is unfinished, or an object is unsound, the task is `needs_decision` and no ref moves. That the checkout is on the task's branch is checked for every ship task, contained or not.
- Before each agent run and each verification Fleet checks that the sandbox really refuses and allows what it should. If it does not, or cannot start, nothing runs and the task is `needs_decision`. It never runs unprotected.
- The environment is `InheritEnv` (by default `PATH`, `HOME`, locale and toolchain settings), cache locations, `Containment.TaskEnv`, and `Project.TaskEnv`. That is what `Environments` receives as `base`; there is no second path. A variable in `Project.TaskEnv` that is not set on the host stops the task and is named; one in `Containment.TaskEnv` is left out. The agent's own credential is not given to verify commands.
- Delivery of a contained task runs no git hooks (`Deliverer.NoHooks` extends that to every task). A git repository inside the checkout, a checked-out submodule included, stops delivery and keeps the checkout from being reclaimed: git would run programs named in that repository's own configuration.
- The task's state directory, its git repository included, is removed when its checkout is reclaimed or discarded, so nothing undelivered stays in the owner's. A checkout whose task committed or stashed something that was never delivered is not reclaimed.
- Scouts are not affected.

**What does not**

- The network is open. Whatever a task is given or can read could be sent somewhere.
- Reading is refused by a list. Anything not on it can be read, such as another project's `config.json`.
- The agent can see its own credential.
- Until delivery the owner's repository does not have the agent's commits: outside a run, `git status` in the checkout and `Commander.TaskDiff` show that work as uncommitted. While a run is going, use `TaskDiff` and not git in the checkout, which would read the task's own repository.
- Only the task's branch is delivered. Its stashes, tags and other branches last until the first run after a delivery, and Git LFS objects of commits the agent made itself are not taken over.
- Work that was taken in by a delivery stays on the task's branch, which is kept, even if the task is discarded later. Delete the branch to be rid of it.
- Fleet itself still pushes and opens pull requests before approval in the `direct-pr` and `no-mistakes` modes.
- `ps` and other setuid programs do not run in the sandbox, so tests that need them fail there.

**Was this task contained?** Ask before doing anything with a task that the owner has not looked at:

```go
iso, err := store.Isolation(ctx, task.ID)
if err != nil || !iso.Contained {
    // leave it to the owner; iso.Reason says why
}
```

The answer comes from what was recorded as the task ran, not from the current settings. A single agent run or verification outside the sandbox makes it false for good.

**External actions.** Ship agents are told to declare external writes (close or comment on an issue or pull request) in an `external-actions` block instead of making them. Nothing is carried out until you ask for it, and only for a `done` task:

```go
states, err := store.ExternalActions(ctx, task.ID)      // show these with the approval
err = cmd.CheckExternalSelection(ctx, task.ID, ids)     // before Approve: refuses an id the task did not declare
_, err = cmd.Approve(ctx, me, task.ID)
_, err = cmd.RunExternalActions(ctx, me, task.ID, ids)  // runs the chosen ones once each, audited; call again to retry failures
```

`Commander.External` replaces the `gh` implementation. An acceptance item that asks for an external write is listed to the agent as one to declare and is not ticked for it; `IssueTracker.ExternalItems` (`fleet.NewItemMatcher`) sets the patterns that recognize one.

**Suspicious calls.** With `Runner.Suspects` set, a tool call that matches a rule is recorded as an `agent.suspicious` event (`rule`, `tool`, `excerpt`) and in the audit log. It is a warning and stops nothing.

Task lifecycle: `queued → running → verifying → review_ready → done`, with `needs_decision`, `failed` and `cancelled` as the exits. A task can also begin as `held`, which leads to `queued` or `cancelled`. `fleet.CanTransition` holds the full table; an illegal change returns a `*fleet.TransitionError`.

## Git Integration

```go
import "github.com/chimerakang/alice-core/git"

info, err := git.Get("/path/to/project")
if err == nil {
    fmt.Printf("branch=%s commit=%s dirty=%v\n", info.Branch, info.CommitHash, info.IsDirty)
}
```

## Architecture

```
Your App
    │
    ├── agent.Agent.Run(message, onUpdate)
    │       │
    │       ├── client.CLIClient  ←──── claude CLI subprocess
    │       ├── memory.UnifiedMemoryResolver  (context bridge)
    │       ├── agent.StorageBackend  (your SQLiteStorage or custom)
    │       └── agent.EventSink  (your WebSocket hub or custom)
    │
    └── fleet.Commander  (optional: one agent run per task, each in its own worktree)
```

## License

MIT
