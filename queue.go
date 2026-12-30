package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"time"
)

type Change struct {
	ID, Head string
	Requires []string
}

type queuedChange struct {
	Change
	entered time.Time
}

// Tip models an immutable tested source snapshot. ID stands in for a real
// synthetic merge commit, and Heads is the fixture runner's simulated checkout.
type Tip struct {
	ID    string
	Heads []string
}

type Ref struct {
	mu  sync.Mutex
	tip Tip
}

func (r *Ref) current() Tip {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.tip
}

func (r *Ref) advance(expected string, next Tip) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.tip.ID != expected {
		return false
	}
	r.tip = next
	return true
}

type Pipeline struct {
	ID, Repository string
	Preflight      Policy
	Integration    Policy
	Trigger        Trigger
	MaxBatch       int
	ReleasePolicy  ReleasePolicy

	ref      *Ref
	evidence *Evidence
	logf     func(string, ...any)

	pending        []queuedChange
	parked         map[string]string
	merged         map[string]bool
	lastTriggerDay string
	lastReleaseDay string
	lastReleased   string
}

func newPipeline(id string, evidence *Evidence, logf func(string, ...any)) *Pipeline {
	initial := Tip{ID: "initial-" + id}
	return &Pipeline{
		ID: id, Repository: id, evidence: evidence, logf: logf,
		Preflight:    Policy{"v1", "preflight-image-v1", "unit-fixtures-v1", 7 * 24 * time.Hour},
		Integration:  Policy{"v1", "integration-image-v1", "e2e-fixtures-v1", 24 * time.Hour},
		Trigger:      defaultTrigger(),
		MaxBatch:     10,
		ref:          &Ref{tip: initial},
		lastReleased: initial.ID,
		parked:       make(map[string]string),
		merged:       make(map[string]bool),
	}
}

func (p *Pipeline) work(stage Stage, subject string, heads []string, policy Policy) Work {
	return Work{
		Request: Request{
			Pipeline: p.ID, Repository: p.Repository, Subject: subject, Stage: stage,
			Revision: policy.Revision, RunnerImage: policy.RunnerImage, Environment: policy.Environment,
		},
		Heads: heads,
	}
}

func (p *Pipeline) Submit(change Change, now time.Time) (bool, error) {
	if change.ID == "" || change.Head == "" {
		return false, fmt.Errorf("change ID and head are required")
	}
	if p.merged[change.ID] || p.parked[change.ID] == change.Head {
		return false, fmt.Errorf("%s is already merged or needs a new revision", change.ID)
	}
	index := slices.IndexFunc(p.pending, func(q queuedChange) bool { return q.ID == change.ID })
	if index >= 0 && p.pending[index].Head != change.Head {
		// The source revision moved. Withdraw the old entry even if the new check fails.
		p.pending = slices.Delete(p.pending, index, index+1)
		index = -1
	}
	work := p.work(Preflight, change.Head, []string{change.Head}, p.Preflight)
	outcome, cached, err := p.evidence.check(work, now, p.Preflight.MaxAge, false)
	if err != nil {
		return false, err
	}
	if outcome != Pass {
		return false, fmt.Errorf("%s preflight: %s", change.ID, outcome)
	}
	if index < 0 {
		p.pending = append(p.pending, queuedChange{change, now})
	} else {
		p.pending[index].Change = change
	}
	delete(p.parked, change.ID)
	p.logf("[%s] admitted %s (%s), proof cache hit: %t", p.ID, change.ID, change.Head, cached)
	return cached, nil
}

func (p *Pipeline) ready(entries []queuedChange, now time.Time) []queuedChange {
	var result []queuedChange
	selected := make(map[string]bool)
	for _, q := range entries {
		if len(result) == p.MaxBatch {
			break
		}
		blocked := slices.ContainsFunc(q.Requires, func(id string) bool {
			return !p.merged[id] && !selected[id]
		})
		request := p.work(Preflight, q.Head, nil, p.Preflight).Request
		if blocked || !p.evidence.cached(request, now, p.Preflight.MaxAge) {
			continue
		}
		selected[q.ID] = true
		result = append(result, q)
	}
	return result
}

func (p *Pipeline) Tick(now time.Time) error {
	batch := p.ready(p.pending, now)
	if len(batch) == 0 {
		return nil
	}
	day, due := p.Trigger.due(now, len(batch), batch[0].entered, p.lastTriggerDay)
	if !due {
		return nil
	}
	if day != "" {
		p.lastTriggerDay = day
	}
	return p.process(batch, now)
}

func (p *Pipeline) process(batch []queuedChange, now time.Time) error {
	for len(batch) > 0 {
		base := p.ref.current()
		full := candidate(base, batch)
		outcome, err := p.probe(full, now, false)
		if err != nil {
			return err
		}
		if outcome == Pass {
			return p.merge(base, full, batch)
		}

		// Establish a green baseline under the same policy before interpreting
		// any failures. A previously merged tip normally supplies this proof.
		outcome, err = p.probe(base, now, false)
		if err != nil {
			return err
		}
		if outcome != Pass {
			return fmt.Errorf("[%s] baseline failed; no change isolated", p.ID)
		}

		prefix, err := p.boundary(base, batch, now)
		if err != nil {
			return err
		}
		if prefix > 0 {
			if err := p.merge(base, candidate(base, batch[:prefix]), batch[:prefix]); err != nil {
				return err
			}
		} else if p.ref.current().ID != base.ID {
			return fmt.Errorf("[%s] base moved during diagnosis", p.ID)
		}
		suspect := batch[prefix]
		p.parked[suspect.ID] = suspect.Head
		p.remove(suspect.ID)
		p.logf("[%s] isolated %s (%s); notify owner of reproduced boundary", p.ID, suspect.ID, suspect.Head)
		batch = p.ready(batch[prefix+1:], now)
	}
	return nil
}

// boundary returns an observed green prefix followed by a reproducibly failing
// prefix. With non-monotone failures it can locate a later failure boundary.
func (p *Pipeline) boundary(base Tip, batch []queuedChange, now time.Time) (int, error) {
	low, high := 0, len(batch)
	for high-low > 1 {
		mid := (low + high) / 2
		outcome, err := p.probe(candidate(base, batch[:mid]), now, false)
		if err != nil {
			return 0, err
		}
		if outcome == Pass {
			low = mid
		} else {
			high = mid
		}
	}
	outcome, err := p.probe(candidate(base, batch[:high]), now, true)
	if err != nil {
		return 0, err
	}
	if outcome != Fail {
		return 0, fmt.Errorf("[%s] boundary failure did not reproduce; no change isolated", p.ID)
	}
	return low, nil
}

func candidate(base Tip, entries []queuedChange) Tip {
	if len(entries) == 0 {
		return base
	}
	// A real VCS adapter would create the merge commit and return its ID.
	// The fixture uses an unambiguous encoding of the ordered merge inputs.
	type identity struct{ ID, Head string }
	inputs := make([]identity, 0, len(entries))
	heads := slices.Clone(base.Heads)
	for _, entry := range entries {
		inputs = append(inputs, identity{entry.ID, entry.Head})
		heads = append(heads, entry.Head)
	}
	encoded, _ := json.Marshal(struct {
		Base    string
		Changes []identity
	}{base.ID, inputs})
	return Tip{ID: fmt.Sprintf("%x", sha256.Sum256(encoded)), Heads: heads}
}

func (p *Pipeline) probe(tip Tip, now time.Time, fresh bool) (Outcome, error) {
	work := p.work(Integration, tip.ID, tip.Heads, p.Integration)
	outcome, cached, err := p.evidence.check(work, now, p.Integration.MaxAge, fresh)
	if err == nil && outcome == Inconclusive {
		outcome, cached, err = p.evidence.check(work, now, p.Integration.MaxAge, true)
	}
	if err != nil {
		return Inconclusive, err
	}
	p.logf("[%s] integration %v: %s (proof cache hit: %t)", p.ID, tip.Heads, outcome, cached)
	if outcome == Inconclusive {
		return outcome, fmt.Errorf("[%s] integration infrastructure retry exhausted", p.ID)
	}
	return outcome, nil
}

func (p *Pipeline) merge(base, tested Tip, entries []queuedChange) error {
	if !p.ref.advance(base.ID, tested) {
		return fmt.Errorf("[%s] base moved; rebuild the candidate before merging", p.ID)
	}
	ids := make([]string, 0, len(entries))
	for _, q := range entries {
		p.merged[q.ID] = true
		p.remove(q.ID)
		ids = append(ids, q.ID)
	}
	p.logf("[%s] merged %v", p.ID, ids)
	return nil
}

func (p *Pipeline) remove(id string) {
	p.pending = slices.DeleteFunc(p.pending, func(q queuedChange) bool { return q.ID == id })
}

// Release simulates publication of the latest verified tip. It consumes the
// daily allowance only after a successful publication.
func (p *Pipeline) Release(now time.Time) bool {
	day, due := p.ReleasePolicy.due(now, p.lastReleaseDay)
	tip := p.ref.current()
	request := p.work(Integration, tip.ID, nil, p.Integration).Request
	if !due || tip.ID == p.lastReleased || !p.evidence.cached(request, now, p.Integration.MaxAge) {
		return false
	}
	p.logf("[%s] released verified snapshot %v", p.ID, tip.Heads)
	p.lastReleased = tip.ID
	p.lastReleaseDay = day
	return true
}
