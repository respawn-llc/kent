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
	o.Claim(a, "phone", Options{})
	o.Claim(b, "phone", Options{Wait: new(time.Minute)})
	end, cycle := o.Observe(b, c, false)
	if cycle != nil {
		t.Fatal(cycle)
	}
	rejected := o.Claim(c, "phone", Options{Wait: new(time.Minute)})
	if len(rejected.Cycle) != 2 || rejected.Cycle[0].To != b || rejected.Pending != nil {
		t.Fatalf("%+v", rejected)
	}
	end()
	if o.Claim(c, "phone", Options{Wait: new(time.Minute)}).Pending == nil {
		t.Fatal("observation survived removal")
	}
}

func TestDisconnect(t *testing.T) {
	o := New()
	defer o.Close()
	a, b := runtimeids.NewSessionID(), runtimeids.NewSessionID()
	o.Claim(a, "pool", Options{})
	r := o.Claim(b, "pool", Options{Wait: new(time.Minute)})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := r.Await(ctx); err != context.Canceled {
		t.Fatal(err)
	}
	o.Release(a, "pool", nil)
	if o.Claim(b, "pool", Options{}).Acquired {
		t.Fatal("disconnected request dropped")
	}
}
func TestCancel(t *testing.T) {
	o := New()
	defer o.Close()
	a, b := runtimeids.NewSessionID(), runtimeids.NewSessionID()
	o.Claim(a, "pool", Options{})
	r := o.Claim(b, "pool", Options{Wait: new(time.Minute)})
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
	o.Claim(a, "pool", Options{})
	wait := Options{Wait: new(time.Minute)}
	first := o.Claim(b, "pool", wait)
	second := o.Claim(c, "pool", wait)
	o.Release(a, "pool", nil)
	if first.Pending == nil || (<-first.Pending).Grant.Session != b || o.Claim(a, "pool", Options{}).Acquired {
		t.Fatal("first waiter bypassed")
	}
	o.Release(b, "pool", nil)
	if second.Pending == nil || (<-second.Pending).Grant.Session != c {
		t.Fatal("second waiter bypassed")
	}
}

func TestReuse(t *testing.T) {
	o := New()
	s := runtimeids.NewSessionID()
	a := o.Claim(s, "phone", Options{})
	b := o.Claim(s, "phone", Options{})
	if !a.Acquired || b.Acquired || a.Grant == nil || *a.Grant != *b.Grant {
		t.Fatalf("%+v %+v", a, b)
	}
}
func TestStaleRelease(t *testing.T) {
	o := New()
	s, other := runtimeids.NewSessionID(), runtimeids.NewSessionID()
	max := uint64(2)
	old := o.Claim(s, "phone", Options{Max: &max}).Grant
	second := o.Claim(other, "phone", Options{}).Grant
	if !o.Release(s, "phone", &old.ID) {
		t.Fatal("release failed")
	}
	fresh := o.Claim(s, "phone", Options{}).Grant
	if fresh.ID == old.ID || fresh.Slot != old.Slot || o.Release(s, "phone", &old.ID) || *o.Claim(s, "phone", Options{}).Grant != *fresh || *o.Claim(other, "phone", Options{}).Grant != *second {
		t.Fatal("replacement or peer changed")
	}
}
