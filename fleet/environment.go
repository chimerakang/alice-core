package fleet

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/chimerakang/alice-core/client"
)

// EnvFunc returns the environment a project's task runs with, as complete
// "KEY=value" entries.
//
// base is the environment the task would get without it: the host's, already
// cleaned for an agent, or for a ship task with Runner.Containment set only
// the minimum and what Containment.TaskEnv and Project.TaskEnv list. The
// function returns base with its changes, or a list built from nothing when
// only chosen variables may reach the task. A project with no settings of its
// own returns base unchanged. base is a copy the function may modify.
//
// Deciding which variables a task may see is this function's job: what it
// returns reaches the agent, and nothing downstream can tell a secret from
// any other value. An error stops the task, and its text is stored on the
// task and shown to the owner, so it must not contain variable values. Return
// a *MissingCredentialError for something the owner has to supply: the task
// then waits for a decision instead of failing. The function should return
// promptly and honour ctx.
type EnvFunc func(ctx context.Context, project Project, task Task, base []string) ([]string, error)

// Environments gives a task's agent and its verification commands the same
// environment. Set one value on both Runner.Environments and
// Verifier.Environments; a nil *Environments leaves both as they are without
// it. It is safe for concurrent use.
type Environments struct {
	provide EnvFunc

	mu sync.Mutex
	// runs holds the environment of each task whose agent finished and
	// whose verification has not started, so a setting changed in between
	// cannot make the two differ.
	runs map[string]taskEnvironment
}

// NewEnvironments returns Environments that ask provide for each run.
func NewEnvironments(provide EnvFunc) *Environments {
	return &Environments{provide: provide}
}

// EventEnvironment is the event type recorded when a task's environment has
// been prepared for its agent or its verification. It holds variable names
// only, never values. It is not recorded for a task that has neither
// Environments nor a Containment.
const EventEnvironment = "environment.prepared"

// What an environment was prepared for, in EventEnvironment.
const (
	environmentForAgent  = "agent"
	environmentForVerify = "verify"
)

const environmentErrorPrefix = "could not prepare the project environment: "

// taskEnvironment is a prepared environment and how it differs from the base.
type taskEnvironment struct {
	vars    []string
	set     []string // names added or changed
	removed []string // names in the base that are gone
}

func (e taskEnvironment) event(purpose string) map[string]any {
	return map[string]any{
		"for": purpose, "applied": len(e.set)+len(e.removed) > 0, "set": e.set, "removed": e.removed,
	}
}

func (e *Environments) enabled() bool { return e != nil && e.provide != nil }

// envBase is what a task's environment is built from.
type envBase struct {
	vars []string
	// listed are entries named in the settings of a contained task. They
	// are part of what an EnvFunc is given, and reported as set.
	listed []string
}

func hostEnvironment() envBase { return envBase{vars: client.CLIEnv()} }

// forRun prepares the environment for a new agent run and keeps it for the
// verification that follows.
func (e *Environments) forRun(ctx context.Context, project Project, task Task, base envBase) (taskEnvironment, error) {
	e.forget(task.ID)
	env, err := e.resolve(ctx, project, task, base)
	if err != nil {
		return taskEnvironment{}, err
	}
	if e == nil {
		return env, nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.runs == nil {
		e.runs = make(map[string]taskEnvironment)
	}
	e.runs[task.ID] = env
	return env, nil
}

// forVerify returns the environment the task's agent ran with. When that run
// was not made through e, for example before a restart, it is prepared anew.
func (e *Environments) forVerify(ctx context.Context, project Project, task Task, base envBase) (taskEnvironment, error) {
	if e == nil {
		return e.resolve(ctx, project, task, base)
	}
	e.mu.Lock()
	env, ok := e.runs[task.ID]
	delete(e.runs, task.ID)
	e.mu.Unlock()
	if ok {
		return env, nil
	}
	return e.resolve(ctx, project, task, base)
}

// forget drops what forRun kept, for a run that will not be verified.
func (e *Environments) forget(taskID string) {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.runs, taskID)
}

// resolve is the one place a task's environment is put together, with or
// without an EnvFunc.
func (e *Environments) resolve(ctx context.Context, project Project, task Task, base envBase) (taskEnvironment, error) {
	vars := slices.Concat(base.vars, base.listed)
	if e.enabled() {
		var err error
		if vars, err = e.provide(ctx, project, task, vars); err != nil {
			return taskEnvironment{}, fmt.Errorf("%s%w", environmentErrorPrefix, err)
		}
	}
	if len(vars) == 0 {
		// To a process launcher an empty list means "inherit everything",
		// the opposite of what it says.
		return taskEnvironment{}, errors.New(environmentErrorPrefix + "the provider returned no variables")
	}
	for i, entry := range vars {
		// The entry itself may be a secret, so only its position is named.
		if name, _, ok := strings.Cut(entry, "="); !ok || name == "" || strings.ContainsRune(entry, 0) {
			return taskEnvironment{}, fmt.Errorf("%sentry %d is not a valid KEY=value pair", environmentErrorPrefix, i+1)
		}
	}
	// The provider may have put back what the base had removed, so the
	// result is cleaned again.
	env := taskEnvironment{vars: client.CleanCLIEnv(vars), set: []string{}, removed: []string{}}
	before, after := envMap(base.vars), envMap(env.vars)
	for name, value := range after {
		if old, ok := before[name]; !ok || old != value {
			env.set = append(env.set, name)
		}
	}
	for name := range before {
		if _, ok := after[name]; !ok {
			env.removed = append(env.removed, name)
		}
	}
	sort.Strings(env.set)
	sort.Strings(env.removed)
	return env, nil
}

// envMap indexes an environment by name. The last entry for a name wins, as
// it does when a process is started.
func envMap(vars []string) map[string]string {
	m := make(map[string]string, len(vars))
	for _, entry := range vars {
		if name, value, ok := strings.Cut(entry, "="); ok {
			m[name] = value
		}
	}
	return m
}
