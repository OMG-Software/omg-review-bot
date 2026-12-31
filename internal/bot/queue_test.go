package bot

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// queueNames is the queue as "#number kind wait", in order.
func queueNames(b *Bot) string {
	var out []string
	for _, q := range b.Queue() {
		kind := "replies"
		if q.Review {
			kind = "review"
		}
		if q.Manual {
			kind += "!"
		}
		out = append(out, fmt.Sprintf("#%d %s %d", q.Number, kind, q.Waits))
	}
	return strings.Join(out, ", ")
}

// Waiting jobs are listed in the order they were queued, each once, with the
// reply checks ahead of the reviews of a lower priority, and a
// manual review asked for meanwhile takes the queued one's place.
func TestQueueInOrder(t *testing.T) {
	b := newProgressBot(t) // no workers run, so everything stays queued
	if q := b.Queue(); len(q) != 0 {
		t.Fatalf("empty queue = %+v", q)
	}
	for _, j := range []job{
		{kind: jobReview, repo: "acme/web", number: 9, org: 500},
		{kind: jobReplies, repo: "acme/web", number: 3},
		{kind: jobReview, repo: "acme/web", number: 5},
		{kind: jobReplies, repo: "acme/web", number: 9},
		{kind: jobReview, repo: "acme/web", number: 5, force: true},
	} {
		b.enqueue(j)
	}
	if got, want := queueNames(b), "#3 replies 0, #9 replies 0, #9 review 0, #5 review! 0"; got != want {
		t.Errorf("queue = %s, want %s", got, want)
	}
	if q := b.Queue()[2]; q.Repo != "acme/web" || q.Account != 500 || q.Since.IsZero() {
		t.Errorf("#9's review = %+v", q)
	}
	b.dequeued(<-b.jobs)
	if got, want := queueNames(b), "#3 replies 0, #9 replies 0, #5 review! 0"; got != want {
		t.Errorf("after the first started: %s, want %s", got, want)
	}
	if len(b.queuedAt) != 3 {
		t.Errorf("%d turns kept for 3 jobs", len(b.queuedAt))
	}
}

// Jobs held for their PR or their organization say so, and the order listed
// is the one they then run in.
func TestQueueOrderIsRunOrder(t *testing.T) {
	e := newWorkerEnv(t)
	e.setSlots(2, 50)
	acme := func(n int, kind jobKind) job { return job{kind: kind, repo: "acme/web", number: n, org: 500} }
	running := acme(1, jobReview)
	e.enqueue(running)
	e.next()
	e.enqueue(acme(1, jobReplies), acme(2, jobReview), acme(3, jobReplies), acme(4, jobReview))
	want := "#1 replies 1, #3 replies 2, #2 review 2, #4 review 2"
	for range 500 { // the free worker takes each in turn, to find it must wait
		if queueNames(e.b) == want {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if got := queueNames(e.b); got != want {
		t.Fatalf("queue = %s, want %s", got, want)
	}
	expected := e.b.Queue()
	e.finish(running)
	for _, q := range expected {
		j := e.next()
		if j.number != q.Number || (j.kind == jobReview) != q.Review {
			t.Fatalf("%s ran, want #%d next", j.key(), q.Number)
		}
		e.finish(j)
	}
	e.waitWorking(0)
	if q := e.b.Queue(); len(q) != 0 || len(e.b.queuedAt) != 0 {
		t.Errorf("left in the queue: %+v", q)
	}
}
