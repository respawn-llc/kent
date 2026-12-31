package leases

import (
	"context"
	"core/shared/runtimeids"
	"testing"
	"time"
)

func TestCycleThroughEarlierWaiter(t *testing.T) {
	o := New()
	defer o.Close()
	a, b, c := runtimeids.NewSessionID(), runtimeids.NewSessionID(), runtimeids.NewSessionID()
	o.Claim(runtimeids.SessionIdentity{ID: a}, "phone", Options{})
	o.Claim(runtimeids.SessionIdentity{ID: b}, "phone", Options{Wait: new(time.Minute)})
	end, cycle := o.Observe(b, c, false)
	if cycle != nil {
		t.Fatal(cycle)
	}
	rejected := o.Claim(runtimeids.SessionIdentity{ID: c}, "phone", Options{Wait: new(time.Minute)})
	if len(rejected.Cycle) != 2 || rejected.Cycle[0].To != b || rejected.Pending != nil {
		t.Fatalf("%+v", rejected)
	}
	end()
	if o.Claim(runtimeids.SessionIdentity{ID: c}, "phone", Options{Wait: new(time.Minute)}).Pending == nil {
		t.Fatal("observation survived removal")
	}
}

func TestDisconnect(t *testing.T) {
	o := New()
	defer o.Close()
	a, b := runtimeids.NewSessionID(), runtimeids.NewSessionID()
	o.Claim(runtimeids.SessionIdentity{ID: a}, "pool", Options{})
	r := o.Claim(runtimeids.SessionIdentity{ID: b}, "pool", Options{Wait: new(time.Minute)})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := r.Await(ctx); err != context.Canceled {
		t.Fatal(err)
	}
	waiting := o.Holdings(b)
	if !waiting.Changed || waiting.NeedsFollowUp {
		t.Fatal("a disconnected wait should refresh context without starting another turn")
	}
	o.Announced(b, waiting, false)
	o.Release(a, "pool", nil)
	if promoted := o.Holdings(b); !promoted.Changed || !promoted.NeedsFollowUp {
		t.Fatal("promotion should trigger the grant follow-up")
	}
	if o.Claim(runtimeids.SessionIdentity{ID: b}, "pool", Options{}).Acquired {
		t.Fatal("disconnected request dropped")
	}
}
func TestPendingReminderTracksHolderChangesAcrossPromotion(t *testing.T) {
	o := New()
	defer o.Close()
	holder := runtimeids.SessionIdentity{ID: runtimeids.NewSessionID()}
	next := runtimeids.SessionIdentity{ID: runtimeids.NewSessionID()}
	waiter := runtimeids.SessionIdentity{ID: runtimeids.NewSessionID()}
	wait := Options{Wait: new(time.Minute)}
	o.Claim(holder, "pool", Options{})
	o.Claim(next, "pool", wait)
	o.Claim(waiter, "pool", wait)
	o.Announced(waiter.ID, o.Holdings(waiter.ID), false)

	o.Release(holder.ID, "pool", nil)
	if !o.Holdings(waiter.ID).Changed {
		t.Fatal("promotion changed the contact for the waiting Session")
	}
	o.Claim(holder, "pool", Options{Force: true})
	o.Release(next.ID, "pool", nil)
	if o.Holdings(waiter.ID).Changed {
		t.Fatal("reacquisition by the same contact repeated the pending reminder")
	}
}

func TestCancel(t *testing.T) {
	o := New()
	defer o.Close()
	a, b := runtimeids.NewSessionID(), runtimeids.NewSessionID()
	o.Claim(runtimeids.SessionIdentity{ID: a}, "pool", Options{})
	r := o.Claim(runtimeids.SessionIdentity{ID: b}, "pool", Options{Wait: new(time.Minute)})
	if !o.Cancel(b, "pool") || !(<-r.Pending).Canceled {
		t.Fatal("cancel failed")
	}
	o.Release(a, "pool", nil)
	if o.Inspect("pool") != nil {
		t.Fatal("canceled request received grant")
	}
}
func TestFIFO(t *testing.T) {
	o := New()
	defer o.Close()
	a, b, c := runtimeids.NewSessionID(), runtimeids.NewSessionID(), runtimeids.NewSessionID()
	o.Claim(runtimeids.SessionIdentity{ID: a}, "pool", Options{})
	wait := Options{Wait: new(time.Minute)}
	first := o.Claim(runtimeids.SessionIdentity{ID: b}, "pool", wait)
	second := o.Claim(runtimeids.SessionIdentity{ID: c}, "pool", wait)
	o.Release(a, "pool", nil)
	if first.Pending == nil || (<-first.Pending).Grant.Session.ID != b || o.Claim(runtimeids.SessionIdentity{ID: a}, "pool", Options{}).Acquired {
		t.Fatal("first waiter bypassed")
	}
	o.Release(b, "pool", nil)
	if second.Pending == nil || (<-second.Pending).Grant.Session.ID != c {
		t.Fatal("second waiter bypassed")
	}
}

func TestReuse(t *testing.T) {
	o := New()
	s := runtimeids.NewSessionID()
	a := o.Claim(runtimeids.SessionIdentity{ID: s}, "phone", Options{})
	b := o.Claim(runtimeids.SessionIdentity{ID: s}, "phone", Options{})
	if !a.Acquired || b.Acquired || a.Grant == nil || *a.Grant != *b.Grant {
		t.Fatalf("%+v %+v", a, b)
	}
}
func TestStaleRelease(t *testing.T) {
	o := New()
	s, other := runtimeids.NewSessionID(), runtimeids.NewSessionID()
	max := uint64(2)
	old := o.Claim(runtimeids.SessionIdentity{ID: s}, "phone", Options{Max: &max}).Grant
	second := o.Claim(runtimeids.SessionIdentity{ID: other}, "phone", Options{}).Grant
	if !o.Release(s, "phone", &old.ID) {
		t.Fatal("release failed")
	}
	fresh := o.Claim(runtimeids.SessionIdentity{ID: s}, "phone", Options{}).Grant
	if fresh.ID == old.ID || fresh.Slot != old.Slot || o.Release(s, "phone", &old.ID) || *o.Claim(runtimeids.SessionIdentity{ID: s}, "phone", Options{}).Grant != *fresh || *o.Claim(runtimeids.SessionIdentity{ID: other}, "phone", Options{}).Grant != *second {
		t.Fatal("replacement or peer changed")
	}
}
