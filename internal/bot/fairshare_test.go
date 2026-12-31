package bot

import (
	"fmt"
	"testing"
	"time"
)

// A slot that comes free goes to an organization with nothing running before
// one that has a job running already, however many of its jobs were queued
// first and whichever job's end freed the slot.
func TestFreeSlotGoesToTheOrgWithTheFewestRunning(t *testing.T) {
	e := newWorkerEnv(t)
	e.setSlots(4, 50)
	of := func(org int64, n int) job {
		return job{kind: jobReview, repo: fmt.Sprintf("org%d/web", org), number: n, org: org}
	}
	var running []job
	for n := range 2 { // two organizations fill the slots, with more waiting
		e.enqueue(of(1, n), of(2, n))
		running = append(running, e.next(), e.next())
	}
	for n := range 5 {
		e.enqueue(of(1, 10+n), of(2, 10+n))
	}
	for _, r := range running[:2] { // one of each organization's
		e.enqueue(job{kind: jobReplies, repo: r.repo, number: r.number, org: r.org})
	}
	third := of(3, 1)
	setPriority(t, e.b, 1, 3, third.repo, 10) // a reply check's, so they're equals
	e.enqueue(third)
	if q := e.b.Queue(); q[0].Repo != third.repo {
		t.Errorf("%s#%d is listed next, want %s", q[0].Repo, q[0].Number, third.repo)
	}
	e.finish(running[0])
	if j := e.next(); j.key() != third.key() {
		t.Fatalf("%s took the free slot, want %s", j.key(), third.key())
	}
	e.finish(third)
	// The organization left with one running is next, not the one with two.
	if j := e.next(); j.org != running[0].org {
		t.Errorf("%s took the next slot, want one of organization %d's", j.key(), running[0].org)
	}
}

// With no one else waiting, an organization's own jobs go on as before.
func TestSlotStaysWithTheOnlyOrg(t *testing.T) {
	e := newWorkerEnv(t)
	e.setSlots(2, 50)
	for n := range 4 {
		e.enqueue(job{kind: jobReview, repo: "acme/web", number: n, org: 500})
	}
	for n := range 4 {
		j := e.next()
		if j.number != n {
			t.Errorf("#%d ran, want #%d", j.number, n)
		}
		e.finish(j)
	}
	e.waitWorking(0)
}

// A job on an organization's own models, whose speed it decides, may hold a
// slot for less time than one on the instance's.
func TestJobTimeOnOwnModels(t *testing.T) {
	b := newProgressBot(t)
	if err := b.store.UpsertOrg(500, "acme", "Organization", 10); err != nil {
		t.Fatal(err)
	}
	if err := b.store.SetOrgModels(500, "sealed"); err != nil {
		t.Fatal(err)
	}
	if own, other := b.jobTime(job{org: 500}), b.jobTime(job{org: 600}); own != 30*time.Minute || other != 45*time.Minute {
		t.Errorf("own models %s, instance's %s", own, other)
	}
}
