package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

type Stage string

const (
	Preflight   Stage = "preflight"
	Integration Stage = "integration"
)

type Policy struct {
	Revision, RunnerImage, Environment string
	MaxAge                             time.Duration
}

type Request struct {
	Pipeline, Repository, Subject      string
	Stage                              Stage
	Revision, RunnerImage, Environment string
}

// Work carries the source snapshot the controller asked the runner to test.
// Request.Subject identifies that snapshot in the signed statement.
type Work struct {
	Request Request
	Heads   []string
}

type Outcome string

const (
	Pass         Outcome = "pass"
	Fail         Outcome = "fail"
	Inconclusive Outcome = "inconclusive"
)

type Statement struct {
	Request    Request
	Outcome    Outcome
	FinishedAt time.Time
	RunID      string
}

type Proof struct {
	KeyID     string
	Statement Statement
	Signature []byte
}

type Verifier struct {
	Keys    map[string]ed25519.PublicKey
	Revoked map[string]bool
}

func (v Verifier) Verify(proof Proof, expected Request, now time.Time, maxAge time.Duration) error {
	key := v.Keys[proof.KeyID]
	if len(key) != ed25519.PublicKeySize || v.Revoked[proof.KeyID] {
		return errors.New("signing key is unknown or revoked")
	}
	message, err := json.Marshal(proof.Statement)
	if err != nil {
		return err
	}
	if !ed25519.Verify(key, message, proof.Signature) {
		return errors.New("invalid signature")
	}
	s := proof.Statement
	if s.Request != expected {
		return errors.New("proof does not match requested check")
	}
	if s.RunID == "" || maxAge <= 0 || s.FinishedAt.After(now) || now.Sub(s.FinishedAt) >= maxAge {
		return errors.New("proof is missing run metadata or is outside the freshness window")
	}
	switch s.Outcome {
	case Pass, Fail, Inconclusive:
		return nil
	default:
		return errors.New("unknown test outcome")
	}
}

type Runner interface {
	Execute(Work, time.Time) (Proof, error)
}

// fixtureController stands in for the trusted Job controller and signing service.
// The simulated PR workload supplies no signing key, policy, or result metadata.
type fixtureController struct {
	private ed25519.PrivateKey
	judge   func(Work) Outcome
	runs    map[Stage]int
	minutes map[Stage]int
}

func newFixtureController(judge func(Work) Outcome) (*fixtureController, Verifier, error) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, Verifier{}, err
	}
	return &fixtureController{
		private: private, judge: judge, runs: make(map[Stage]int), minutes: make(map[Stage]int),
	}, Verifier{
		Keys: map[string]ed25519.PublicKey{"demo-key": public}, Revoked: make(map[string]bool),
	}, nil
}

func (r *fixtureController) Execute(work Work, now time.Time) (Proof, error) {
	stage := work.Request.Stage
	r.runs[stage]++
	cost := 20
	if stage == Preflight {
		cost = 2
	}
	r.minutes[stage] += cost
	statement := Statement{
		Request: work.Request, Outcome: r.judge(work), FinishedAt: now,
		RunID: fmt.Sprintf("%s-%d", stage, r.runs[stage]),
	}
	message, err := json.Marshal(statement)
	if err != nil {
		return Proof{}, err
	}
	return Proof{"demo-key", statement, ed25519.Sign(r.private, message)}, nil
}

// Evidence is an in-memory stand-in for the platform's proof store and CI verifier.
type Evidence struct {
	runner    Runner
	verifier  Verifier
	retention time.Duration
	cache     map[Request]Proof
}

func (e *Evidence) cached(request Request, now time.Time, maxAge time.Duration) bool {
	proof, found := e.cache[request]
	if !found {
		return false
	}
	if now.Sub(proof.Statement.FinishedAt) >= e.retention {
		delete(e.cache, request)
		return false
	}
	return proof.Statement.Outcome == Pass && e.verifier.Verify(proof, request, now, maxAge) == nil
}

func (e *Evidence) check(work Work, now time.Time, maxAge time.Duration, fresh bool) (Outcome, bool, error) {
	request := work.Request
	if !fresh && e.cached(request, now, maxAge) {
		return Pass, true, nil
	}
	proof, err := e.runner.Execute(work, now)
	if err != nil {
		return Inconclusive, false, err
	}
	if err := e.verifier.Verify(proof, request, now, maxAge); err != nil {
		return Inconclusive, false, err
	}
	switch proof.Statement.Outcome {
	case Pass:
		e.cache[request] = proof
	case Fail:
		// A confirmed failure invalidates any previously reusable pass for this input.
		delete(e.cache, request)
	}
	return proof.Statement.Outcome, false, nil
}
