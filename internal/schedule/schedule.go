// Package schedule runs upgrades and scalings of workload clusters in a maintenance window, once approved.
//
// An operator requests an operation for a window (start, end); an administrator of the environment approves it
// (an administrator's own requests are approved at once). In its window, once the cluster is Healthy and no other
// operation of the cluster is rolling out, the hub applies it as an operator would, then follows the rollout until
// the cluster is Healthy again (done) or the rollout does not end in time (failed). A window that ends before the
// operation could start expires it.
package schedule

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"capi-dashboard/internal/audit"
	"capi-dashboard/internal/core"
)

// Kinds of operations.
const (
	Upgrade = "upgrade"
	Scale   = "scale"
)

// Statuses.
const (
	Pending   = "pending"   // waits for an administrator's approval
	Approved  = "approved"  // waits for its window (and a Healthy cluster)
	Running   = "running"   // applied: the rollout is followed
	Done      = "done"      // the cluster is Healthy with the change
	Failed    = "failed"    // could not be applied, or the rollout did not end in time
	Rejected  = "rejected"  // refused by an administrator
	Cancelled = "cancelled" // withdrawn before it ran
	Expired   = "expired"   // its window ended before it could start
)

// Limits.
const (
	MaxWindow     = 7 * 24 * time.Hour
	MaxAhead      = 90 * 24 * time.Hour
	RolloutLimit  = 3 * time.Hour    // a running operation not Healthy by then is failed
	Settle        = 90 * time.Second // the controllers start the rollout: Healthy right after applying means nothing yet
	KeepFinished  = 90 * 24 * time.Hour
	MaxOperations = 2000
)

// Op is a scheduled operation.
type Op struct {
	ID         string       `json:"id"`
	Kind       string       `json:"kind"`
	Management string       `json:"management"`
	Env        string       `json:"env,omitempty"`
	Namespace  string       `json:"namespace"`
	Cluster    string       `json:"cluster"`
	Version    string       `json:"version,omitempty"` // upgrade: target version
	Target     *core.Target `json:"target,omitempty"`  // scale: control plane or MachineDeployment
	Replicas   int64        `json:"replicas,omitempty"`
	From       string       `json:"from,omitempty"` // state when requested: "v1.34.2", "2 replicas"
	Note       string       `json:"note,omitempty"` // reason, change ticket…

	Start time.Time `json:"start"`
	End   time.Time `json:"end"`

	RequestedBy string    `json:"requestedBy"`
	RequestedAt time.Time `json:"requestedAt"`
	ApprovedBy  string    `json:"approvedBy,omitempty"`
	ApprovedAt  time.Time `json:"approvedAt,omitzero"`
	DecidedBy   string    `json:"decidedBy,omitempty"` // rejected / cancelled by

	Status     string    `json:"status"`
	Message    string    `json:"message,omitempty"`
	StartedAt  time.Time `json:"startedAt,omitzero"`
	FinishedAt time.Time `json:"finishedAt,omitzero"`
}

// Describe: "upgrade to v1.35.8", "scale MachineDeployment md-0 to 3 replicas".
func (o Op) Describe() string {
	if o.Kind == Upgrade {
		return "upgrade to " + o.Version
	}
	t := "control plane"
	if o.Target != nil && o.Target.Kind == "MachineDeployment" {
		t = "MachineDeployment " + o.Target.Name
	}
	return fmt.Sprintf("scale %s to %d replicas", t, o.Replicas)
}

func (o Op) where() string { return fmt.Sprintf("%s/%s on %s", o.Namespace, o.Cluster, o.Management) }

func (o Op) active() bool { return o.Status == Pending || o.Status == Approved || o.Status == Running }

// Runner applies operations and reads the clusters (the hub's registry).
type Runner interface {
	Summary(management, namespace, name string) (*core.ClusterSummary, error)
	Upgrade(ctx context.Context, management, namespace, name, version string) (*core.Result, error)
	Scale(ctx context.Context, management, namespace, name string, t core.Target, replicas int64) (*core.Result, error)
}

// Backend keeps the operations (nil: memory only).
type Backend interface {
	Load(ctx context.Context) ([]Op, error)
	Save(ctx context.Context, ops []Op) error
	Describe() string
}

// Scheduler holds the operations and runs them.
type Scheduler struct {
	runner  Runner
	backend Backend
	journal *audit.Journal
	// OnChange is called when an operation changes status (notifications). Set before Run.
	OnChange func(Op)

	mu  sync.Mutex
	ops []Op
	now func() time.Time
}

func New(ctx context.Context, runner Runner, backend Backend, journal *audit.Journal) *Scheduler {
	s := &Scheduler{runner: runner, backend: backend, journal: journal, now: time.Now}
	if backend != nil {
		lctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		ops, err := backend.Load(lctx)
		if err != nil {
			log.Printf("schedule: cannot load the operations: %v", err)
		}
		s.ops = ops
	}
	return s
}

// Persisted: the operations survive a restart of the hub.
func (s *Scheduler) Persisted() bool { return s.backend != nil }

func newID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

var versionRe = regexp.MustCompile(`^v\d+\.\d+\.\d+$`)

func bad(format string, a ...any) error { return core.BadRequest(format, a...) }

// Create validates and adds an operation. approved: the requester may approve it (an administrator).
func (s *Scheduler) Create(o Op, approved bool) (Op, error) {
	now := s.now()
	switch o.Kind {
	case Upgrade:
		if !versionRe.MatchString(o.Version) {
			return o, bad("Invalid version %q (e.g. v1.35.8)", o.Version)
		}
		o.Target, o.Replicas = nil, 0
	case Scale:
		if o.Target == nil || (o.Target.Kind != "MachineDeployment" && !strings.HasSuffix(o.Target.Kind, "ControlPlane")) {
			return o, bad("Scale: choose the control plane or a MachineDeployment")
		}
		if o.Replicas < 0 || o.Replicas > 500 {
			return o, bad("Invalid number of replicas")
		}
		o.Version = ""
	default:
		return o, bad("Unknown kind %q (upgrade, scale)", o.Kind)
	}
	if o.End.IsZero() {
		o.End = o.Start.Add(4 * time.Hour)
	}
	switch {
	case o.Start.IsZero():
		return o, bad("The window needs a start")
	case o.End.Before(now.Add(5 * time.Minute)):
		return o, bad("The window must end in the future (5 minutes at least)")
	case !o.End.After(o.Start):
		return o, bad("The window must end after it starts")
	case o.End.Sub(o.Start) > MaxWindow:
		return o, bad("A window lasts 7 days at most")
	case o.Start.After(now.Add(MaxAhead)):
		return o, bad("A window starts within 90 days")
	}
	if len(o.Note) > 500 {
		return o, bad("The note is limited to 500 characters")
	}
	o.ID, o.RequestedAt, o.Status = newID(), now.UTC(), Pending
	o.Start, o.End = o.Start.UTC(), o.End.UTC()
	o.Message = "Waiting for an administrator's approval"
	if approved {
		o.Status, o.ApprovedBy, o.ApprovedAt, o.Message = Approved, o.RequestedBy, now.UTC(), "Approved by its requester (administrator)"
	}
	s.mu.Lock()
	s.ops = append(s.ops, o)
	s.mu.Unlock()
	s.save()
	s.changed(o)
	return o, nil
}

// Get returns an operation.
func (s *Scheduler) Get(id string) (Op, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, o := range s.ops {
		if o.ID == id {
			return o, true
		}
	}
	return Op{}, false
}

func (s *Scheduler) update(id string, f func(*Op) error) (Op, error) {
	s.mu.Lock()
	var out Op
	var err error
	found := false
	for i := range s.ops {
		if s.ops[i].ID == id {
			found = true
			if err = f(&s.ops[i]); err == nil {
				out = s.ops[i]
			}
			break
		}
	}
	s.mu.Unlock()
	if !found {
		return out, &core.HTTPError{Code: 404, Msg: "Operation not found"}
	}
	if err == nil {
		s.save()
		s.changed(out)
	}
	return out, err
}

// Approve: by an administrator other than the requester (four eyes).
func (s *Scheduler) Approve(id, user string) (Op, error) {
	return s.update(id, func(o *Op) error {
		if o.Status != Pending {
			return bad("Only a pending operation can be approved (this one is %s)", o.Status)
		}
		if o.RequestedBy == user {
			return bad("An operation is approved by another administrator than its requester")
		}
		o.Status, o.ApprovedBy, o.ApprovedAt = Approved, user, s.now().UTC()
		o.Message = "Approved: runs in its window, once the cluster is Healthy"
		return nil
	})
}

// Reject: by an administrator.
func (s *Scheduler) Reject(id, user, reason string) (Op, error) {
	return s.update(id, func(o *Op) error {
		if o.Status != Pending && o.Status != Approved {
			return bad("Only a pending or approved operation can be rejected (this one is %s)", o.Status)
		}
		o.Status, o.DecidedBy, o.FinishedAt = Rejected, user, s.now().UTC()
		o.Message = "Rejected by " + user
		if reason != "" {
			o.Message += ": " + reason
		}
		return nil
	})
}

// Cancel: by its requester or an administrator, before it runs.
func (s *Scheduler) Cancel(id, user string) (Op, error) {
	return s.update(id, func(o *Op) error {
		if o.Status != Pending && o.Status != Approved {
			return bad("Only a pending or approved operation can be cancelled (this one is %s)", o.Status)
		}
		o.Status, o.DecidedBy, o.FinishedAt, o.Message = Cancelled, user, s.now().UTC(), "Cancelled by "+user
		return nil
	})
}

// List: the operations visible to a user, newest window first.
func (s *Scheduler) List(visible func(Op) bool) []Op {
	s.mu.Lock()
	out := []Op{}
	for _, o := range s.ops {
		if visible == nil || visible(o) {
			out = append(out, o)
		}
	}
	s.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].active() != out[j].active() {
			return out[i].active()
		}
		if out[i].active() {
			return out[i].Start.Before(out[j].Start)
		}
		return out[i].Start.After(out[j].Start)
	})
	return out
}

// Run checks the operations every interval until ctx is done.
func (s *Scheduler) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		s.Tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Tick advances every operation by one step.
func (s *Scheduler) Tick(ctx context.Context) {
	now := s.now()
	s.mu.Lock()
	ops := append([]Op(nil), s.ops...)
	s.mu.Unlock()
	running := map[string]bool{}
	for _, o := range ops {
		if o.Status == Running {
			running[o.Management+"/"+o.Namespace+"/"+o.Cluster] = true
		}
	}
	for _, o := range ops {
		key := o.Management + "/" + o.Namespace + "/" + o.Cluster
		switch o.Status {
		case Pending, Approved:
			if now.After(o.End) {
				msg := "Its window ended before it could start"
				if o.Status == Pending {
					msg = "Not approved before the end of its window"
				}
				s.finish(o.ID, Expired, msg, now)
				continue
			}
			if o.Status != Approved || now.Before(o.Start) {
				continue
			}
			c, err := s.runner.Summary(o.Management, o.Namespace, o.Cluster)
			switch {
			case err != nil:
				s.note(o.ID, "Waiting: "+err.Error())
			case c == nil:
				s.finish(o.ID, Failed, "The cluster no longer exists", now)
			case c.Deleting:
				s.finish(o.ID, Failed, "The cluster is being deleted", now)
			case running[key]:
				s.note(o.ID, "Waiting for another operation of the cluster to end")
			case c.Paused:
				s.note(o.ID, "Waiting: the cluster is paused")
			case c.Health != "Healthy":
				s.note(o.ID, "Waiting for the cluster to be Healthy (now "+c.Health+")")
			case o.Kind == Upgrade && c.Version == o.Version && len(c.Versions) <= 1:
				s.finish(o.ID, Done, "The cluster already runs "+o.Version, now)
			default:
				running[key] = true
				s.apply(ctx, o, now)
			}
		case Running:
			c, err := s.runner.Summary(o.Management, o.Namespace, o.Cluster)
			switch {
			case err != nil:
				// the management cluster is unreachable: try again later
			case c == nil:
				s.finish(o.ID, Failed, "The cluster disappeared during the rollout", now)
			case now.Sub(o.StartedAt) < Settle:
			case c.Health == "Healthy" && reached(o, c):
				s.finish(o.ID, Done, fmt.Sprintf("Done in %s: the cluster is Healthy", now.Sub(o.StartedAt).Round(time.Second)), now)
			case now.Sub(o.StartedAt) > RolloutLimit:
				s.finish(o.ID, Failed, fmt.Sprintf("The rollout did not end within %s (cluster %s: %s)", RolloutLimit, c.Health, c.Message), now)
			default:
				s.note(o.ID, "Rolling out (cluster "+c.Health+")")
			}
		}
	}
	s.prune(now)
}

func (s *Scheduler) apply(ctx context.Context, o Op, now time.Time) {
	actx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	var res *core.Result
	var err error
	action, details := "Scheduled upgrade", o.From+" → "+o.Version
	if o.Kind == Upgrade {
		res, err = s.runner.Upgrade(actx, o.Management, o.Namespace, o.Cluster, o.Version)
	} else {
		action, details = "Scheduled scale", fmt.Sprintf("%s %s → %d replicas", o.Target.Kind, o.Target.Name, o.Replicas)
		res, err = s.runner.Scale(actx, o.Management, o.Namespace, o.Cluster, *o.Target, o.Replicas)
	}
	e := audit.Entry{Time: now, User: "scheduler", Source: "schedule", Role: fmt.Sprintf("requested by %s, approved by %s", o.RequestedBy, o.ApprovedBy),
		Management: o.Management, Env: o.Env, Namespace: o.Namespace, Cluster: o.Cluster, Action: action, Details: details}
	if err != nil {
		e.Result, e.Message = audit.Error, err.Error()
		s.journal.Record(e)
		s.finish(o.ID, Failed, "Not applied: "+err.Error(), now)
		return
	}
	e.Message = res.Message
	s.journal.Record(e)
	_, _ = s.update(o.ID, func(x *Op) error {
		x.Status, x.StartedAt, x.Message = Running, now.UTC(), res.Message
		return nil
	})
}

func (s *Scheduler) finish(id, status, msg string, now time.Time) {
	_, _ = s.update(id, func(o *Op) error {
		o.Status, o.Message, o.FinishedAt = status, msg, now.UTC()
		return nil
	})
}

// note changes the message of an operation without notifying (waiting reasons).
func (s *Scheduler) note(id, msg string) {
	s.mu.Lock()
	changed := false
	for i := range s.ops {
		if s.ops[i].ID == id && s.ops[i].Message != msg {
			s.ops[i].Message, changed = msg, true
		}
	}
	s.mu.Unlock()
	if changed {
		s.save()
	}
}

// prune drops finished operations past KeepFinished, and the oldest past MaxOperations.
func (s *Scheduler) prune(now time.Time) {
	s.mu.Lock()
	kept := s.ops[:0]
	for _, o := range s.ops {
		if o.active() || now.Sub(o.FinishedAt) < KeepFinished {
			kept = append(kept, o)
		}
	}
	if len(kept) > MaxOperations {
		kept = kept[len(kept)-MaxOperations:]
	}
	pruned := len(kept) != len(s.ops)
	s.ops = kept
	s.mu.Unlock()
	if pruned {
		s.save()
	}
}

func (s *Scheduler) changed(o Op) {
	if s.OnChange != nil {
		s.OnChange(o)
	}
}

func (s *Scheduler) save() {
	if s.backend == nil {
		return
	}
	s.mu.Lock()
	ops := append([]Op(nil), s.ops...)
	s.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := s.backend.Save(ctx, ops); err != nil {
		log.Printf("schedule: cannot save the operations: %v", err)
	}
}

// reached: the cluster shows the change: every machine on the new version, or the replicas ready.
func reached(o Op, c *core.ClusterSummary) bool {
	if o.Kind == Upgrade {
		return c.Version == o.Version && len(c.Versions) <= 1
	}
	if strings.HasSuffix(o.Target.Kind, "ControlPlane") {
		return c.ControlPlane.Desired == o.Replicas && c.ControlPlane.Ready == o.Replicas
	}
	return c.Workers.Ready == c.Workers.Desired
}
