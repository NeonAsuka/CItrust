package main

import (
	"slices"
	"testing"
	"time"
)

func testPipeline(t *testing.T, judge func(Work) Outcome) (*Pipeline, *fixtureController) {
	t.Helper()
	runner, verifier, err := newFixtureController(judge)
	if err != nil {
		t.Fatal(err)
	}
	evidence := &Evidence{runner, verifier, 60 * 24 * time.Hour, make(map[Request]Proof)}
	return newPipeline("test", evidence, func(string, ...any) {}), runner
}

func submitAll(t *testing.T, p *Pipeline, now time.Time, changes ...Change) {
	t.Helper()
	for _, change := range changes {
		if _, err := p.Submit(change, now); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCountOrAgeAndCache(t *testing.T) {
	p, runner := testPipeline(t, func(Work) Outcome { return Pass })
	now := time.Unix(0, 0)
	change := Change{ID: "first", Head: "a"}
	submitAll(t, p, now, change)
	hit, err := p.Submit(change, now)
	if err != nil || !hit || runner.runs[Preflight] != 1 {
		t.Fatalf("identical preflight: hit=%t, runs=%d, err=%v", hit, runner.runs[Preflight], err)
	}
	if err := p.Tick(now); err != nil || runner.runs[Integration] != 0 {
		t.Fatalf("CI started before count or age threshold: %v", err)
	}
	p.Preflight.Revision = "v2"
	if err := p.Tick(now.Add(p.Trigger.MaxWait)); err != nil || runner.runs[Integration] != 0 {
		t.Fatalf("CI admitted a stale policy proof: %v", err)
	}
	submitAll(t, p, now, change)
	if err := p.Tick(now.Add(p.Trigger.MaxWait)); err != nil || !p.merged["first"] {
		t.Fatalf("CI did not drain the aged entry: %v", err)
	}
	if runner.runs[Preflight] != 2 || runner.runs[Integration] != 1 {
		t.Fatalf("unexpected run counts: %v", runner.runs)
	}
}

func TestProofRejectsTamperingWrongScopeAndRevocation(t *testing.T) {
	p, runner := testPipeline(t, func(Work) Outcome { return Pass })
	now := time.Unix(0, 0)
	work := p.work(Preflight, "a", []string{"a"}, p.Preflight)
	proof, err := runner.Execute(work, now)
	if err != nil {
		t.Fatal(err)
	}
	verify := func(proof Proof, request Request, when time.Time) error {
		return p.evidence.verifier.Verify(proof, request, when, p.Preflight.MaxAge)
	}
	if err := verify(proof, work.Request, now); err != nil {
		t.Fatal(err)
	}
	wrongScope := work.Request
	wrongScope.Stage = Integration
	if verify(proof, wrongScope, now) == nil {
		t.Fatal("accepted evidence for a different stage")
	}
	tampered := proof
	tampered.Statement.Outcome = Fail
	if verify(tampered, work.Request, now) == nil {
		t.Fatal("accepted a modified statement")
	}
	if verify(proof, work.Request, now.Add(p.Preflight.MaxAge)) == nil {
		t.Fatal("accepted expired evidence")
	}
	p.evidence.verifier.Revoked[proof.KeyID] = true
	if verify(proof, work.Request, now) == nil {
		t.Fatal("accepted a revoked key")
	}
}

func TestRecoverySkipsBlockedChangesAndRechecksNewCandidate(t *testing.T) {
	p, runner := testPipeline(t, func(work Work) Outcome {
		if work.Request.Stage == Integration && slices.Contains(work.Heads, "bad") {
			return Fail
		}
		return Pass
	})
	p.Trigger = Trigger{Mode: Immediate}
	now := time.Unix(0, 0)
	submitAll(t, p, now,
		Change{ID: "prefix", Head: "good"},
		Change{ID: "suspect", Head: "bad"},
		Change{ID: "dependent", Head: "consumer", Requires: []string{"suspect"}},
		Change{ID: "other", Head: "independent"},
	)
	if err := p.Tick(now); err != nil {
		t.Fatal(err)
	}
	if p.parked["suspect"] != "bad" || !p.merged["prefix"] || !p.merged["other"] || p.merged["dependent"] {
		t.Fatalf("unexpected recovery: parked=%v, merged=%v", p.parked, p.merged)
	}
	if !slices.Equal(p.ref.current().Heads, []string{"good", "independent"}) {
		t.Fatalf("unexpected tested tip: %v", p.ref.current())
	}
	before := runner.runs[Integration]
	if err := p.Tick(now); err != nil || runner.runs[Integration] != before {
		t.Fatalf("blocked changes triggered CI: runs=%d, err=%v", runner.runs[Integration], err)
	}
	if _, err := p.Submit(Change{ID: "suspect", Head: "bad"}, now); err == nil {
		t.Fatal("accepted the isolated revision without a change")
	}
}

func TestNonReproducingFailureDoesNotParkAChange(t *testing.T) {
	attempts := 0
	p, _ := testPipeline(t, func(work Work) Outcome {
		if work.Request.Stage == Integration && len(work.Heads) == 1 {
			attempts++
			if attempts == 1 {
				return Fail
			}
		}
		return Pass
	})
	p.Trigger = Trigger{Mode: Immediate}
	now := time.Unix(0, 0)
	submitAll(t, p, now, Change{ID: "first", Head: "a"})
	if err := p.Tick(now); err == nil || len(p.parked) != 0 || p.merged["first"] {
		t.Fatalf("unexpected result for flaky failure: err=%v parked=%v merged=%v", err, p.parked, p.merged)
	}
}

func TestNightlyReleaseAndScheduledCIRespectLocalDate(t *testing.T) {
	p, runner := testPipeline(t, func(Work) Outcome { return Pass })
	zone, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		t.Fatal(err)
	}
	// On this date the local 01:00 hour occurs twice.
	window := Window{Zone: zone, StartMinute: 60, EndMinute: 120}
	p.Trigger = Trigger{Mode: Scheduled, Window: window}
	p.ReleasePolicy.Window = &window
	early := time.Date(2026, 11, 1, 7, 0, 0, 0, time.UTC)
	first := early.Add(time.Hour)
	second := first.Add(time.Hour + 10*time.Minute)
	submitAll(t, p, early, Change{ID: "first", Head: "a"})
	if err := p.Tick(early); err != nil || runner.runs[Integration] != 0 {
		t.Fatalf("started before the window: %v", err)
	}
	if err := p.Tick(first); err != nil || !p.Release(first) {
		t.Fatalf("first local window did not merge and release: %v", err)
	}
	submitAll(t, p, first, Change{ID: "second", Head: "b"})
	if err := p.Tick(second); err != nil || runner.runs[Integration] != 1 {
		t.Fatalf("repeated local hour triggered a second scheduled batch: %v", err)
	}
	p.Trigger = Trigger{Mode: Immediate}
	if err := p.Tick(second); err != nil || p.Release(second) {
		t.Fatalf("second tip released in the repeated local hour: %v", err)
	}
	nextWindow := time.Date(2026, 11, 2, 1, 0, 0, 0, zone)
	if !p.Release(nextWindow) {
		t.Fatal("pending tip did not release the next local day")
	}
}

func TestRefRejectsStalePromotion(t *testing.T) {
	ref := &Ref{tip: Tip{ID: "old"}}
	if !ref.advance("old", Tip{ID: "new"}) || ref.advance("old", Tip{ID: "stale"}) {
		t.Fatal("compare-and-swap did not reject the stale candidate")
	}
}
