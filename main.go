package main

import (
	"fmt"
	"log"
	"slices"
	"time"
)

func main() {
	if err := demo(); err != nil {
		log.Fatal(err)
	}
}

func demo() error {
	runner, verifier, err := newFixtureController(func(work Work) Outcome {
		if work.Request.Stage == Integration && slices.Contains(work.Heads, "broken-api") {
			return Fail
		}
		return Pass
	})
	if err != nil {
		return err
	}
	evidence := &Evidence{runner, verifier, 60 * 24 * time.Hour, make(map[Request]Proof)}
	logf := func(format string, args ...any) { fmt.Printf(format+"\n", args...) }
	utc := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)

	fmt.Println("CItrust demo")
	fmt.Println("\n== All-green batch and proof reuse ==")
	batch := newPipeline("batch", evidence, logf)
	batch.Trigger.Count = 3
	for _, c := range []Change{{ID: "PR-1", Head: "a"}, {ID: "PR-2", Head: "b"}, {ID: "PR-3", Head: "c"}} {
		if _, err := batch.Submit(c, utc); err != nil {
			return err
		}
	}
	if _, err := batch.Submit(Change{ID: "PR-1", Head: "a"}, utc); err != nil {
		return err
	}
	if err := batch.Tick(utc); err != nil {
		return err
	}
	batch.Release(utc)
	simulated := runner.minutes[Preflight] + runner.minutes[Integration]
	fmt.Printf("Simulated runner minutes for three changes: %d batched (%d preflight + %d integration), per-PR baseline: %d runner minutes\n",
		simulated, runner.minutes[Preflight], runner.minutes[Integration], 3*20)

	fmt.Println("\n== Failure isolation, dependency blocking and policy change ==")
	repair := newPipeline("repair", evidence, logf)
	repair.Trigger = Trigger{Mode: Immediate}
	for _, c := range []Change{
		{ID: "PR-4", Head: "good-prefix"},
		{ID: "PR-5", Head: "broken-api"},
		{ID: "PR-6", Head: "consumer", Requires: []string{"PR-5"}},
		{ID: "PR-7", Head: "independent"},
	} {
		if _, err := repair.Submit(c, utc); err != nil {
			return err
		}
	}
	if err := repair.Tick(utc); err != nil {
		return err
	}
	repair.Preflight.Revision = "v2"
	if _, err := repair.Submit(Change{ID: "PR-6", Head: "consumer", Requires: []string{"PR-5"}}, utc); err != nil {
		return err
	}
	if _, err := repair.Submit(Change{ID: "PR-5", Head: "fixed-api"}, utc); err != nil {
		return err
	}
	if err := repair.Tick(utc); err != nil {
		return err
	}
	// PR-6 remains queued until its dependency is part of the tested base.
	if err := repair.Tick(utc); err != nil {
		return err
	}

	fmt.Println("\n== Daytime CI with one nightly release ==")
	zone, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		return err
	}
	nightly := newPipeline("nightly", evidence, logf)
	nightly.Trigger = Trigger{Mode: Immediate}
	nightly.ReleasePolicy.Window = &Window{Zone: zone, StartMinute: 0, EndMinute: 60}
	if _, err := nightly.Submit(Change{ID: "PR-8", Head: "report-v1"}, utc); err != nil {
		return err
	}
	if err := nightly.Tick(utc); err != nil {
		return err
	}
	fmt.Printf("Released during the day: %t\n", nightly.Release(utc))
	midnight := time.Date(2026, 12, 30, 0, 0, 0, 0, zone)
	fmt.Printf("Released in the midnight window: %t\n", nightly.Release(midnight))
	later := midnight.Add(10 * time.Minute)
	if _, err := nightly.Submit(Change{ID: "PR-9", Head: "report-v2"}, later); err != nil {
		return err
	}
	if err := nightly.Tick(later); err != nil {
		return err
	}
	fmt.Printf("Released a second verified tip on the same local day: %t\n", nightly.Release(later))
	nextMidnight := midnight.AddDate(0, 0, 1)
	fmt.Printf("Released the waiting tip the following night: %t\n", nightly.Release(nextMidnight))

	fmt.Println("\n== CI restricted to a local-time window ==")
	scheduled := newPipeline("scheduled", evidence, logf)
	scheduled.Trigger = Trigger{Mode: Scheduled, Window: Window{Zone: zone, StartMinute: 0, EndMinute: 5}}
	if _, err := scheduled.Submit(Change{ID: "PR-10", Head: "scheduled-change"}, utc); err != nil {
		return err
	}
	if err := scheduled.Tick(utc); err != nil {
		return err
	}
	fmt.Printf("Merged during the day: %t\n", scheduled.merged["PR-10"])
	if err := scheduled.Tick(midnight); err != nil {
		return err
	}
	fmt.Printf("Merged in the CI window: %t\n", scheduled.merged["PR-10"])
	return nil
}
