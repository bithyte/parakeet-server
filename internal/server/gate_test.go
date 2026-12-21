package server

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestGateCapacity(t *testing.T) {
	g := newGate(1) // one running plus one waiting
	t1, err := g.Enter()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.Enter(); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Enter(); !errors.Is(err, errQueueFull) {
		t.Fatalf("third Enter: got %v, want errQueueFull", err)
	}
	t1.Release()
	if _, err := g.Enter(); err != nil {
		t.Fatalf("Enter after Release: %v", err)
	}
}

func TestGateZeroQueue(t *testing.T) {
	g := newGate(0)
	t1, err := g.Enter()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.Enter(); !errors.Is(err, errQueueFull) {
		t.Fatalf("got %v, want errQueueFull", err)
	}
	t1.Release()
	if _, err := newGate(-3).Enter(); err != nil {
		t.Fatalf("negative queue treated as 0, Enter: %v", err)
	}
}

func TestGateOneRunsAtATime(t *testing.T) {
	g := newGate(1)
	t1, _ := g.Enter()
	t2, _ := g.Enter()
	if err := t1.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := make(chan error, 1)
	go func() { got <- t2.Wait(context.Background()) }()
	select {
	case err := <-got:
		t.Fatalf("second Wait returned while the first held the slot: %v", err)
	default:
	}
	t1.Release()
	select {
	case err := <-got:
		if err != nil {
			t.Fatalf("second Wait: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("second Wait never got the slot")
	}
	t2.Release()
}

func TestGateWaitCancelFreesPlace(t *testing.T) {
	g := newGate(1)
	t1, _ := g.Enter()
	t1.Wait(context.Background())
	t2, _ := g.Enter()
	ctx, cancel := context.WithCancel(context.Background())
	got := make(chan error, 1)
	go func() { got <- t2.Wait(ctx) }()
	cancel()
	if err := <-got; !errors.Is(err, context.Canceled) {
		t.Fatalf("Wait: got %v, want context.Canceled", err)
	}
	if _, err := g.Enter(); !errors.Is(err, errQueueFull) {
		t.Fatalf("place is held until Release; got %v", err)
	}
	t2.Release()
	t3, err := g.Enter()
	if err != nil {
		t.Fatalf("Enter after the waiter left: %v", err)
	}
	t3.Release()
	t1.Release()
}

func TestGateCancelledWaitNeverTakesFreeSlot(t *testing.T) {
	g := newGate(0)
	tk, _ := g.Enter()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for i := 0; i < 200; i++ {
		if err := tk.Wait(ctx); err == nil {
			t.Fatal("Wait with a cancelled context succeeded")
		}
		if len(g.run) != 0 {
			t.Fatal("cancelled Wait left the run slot taken")
		}
	}
	tk.Release()
}

func TestGateReleaseIsIdempotent(t *testing.T) {
	g := newGate(0)
	tk, _ := g.Enter()
	tk.Wait(context.Background())
	tk.Release()
	tk.Release()
	if len(g.places) != 0 || len(g.run) != 0 {
		t.Fatalf("after Release: %d places, %d run slots held", len(g.places), len(g.run))
	}
	if _, err := g.Enter(); err != nil {
		t.Fatal(err)
	}
}

func TestGateClose(t *testing.T) {
	g := newGate(1)
	tk, _ := g.Enter()
	tk.Wait(context.Background())
	if g.Close(10 * time.Millisecond) {
		t.Fatal("Close reported idle while a ticket was running")
	}
	tk.Release()
	if !g.Close(5 * time.Second) {
		t.Fatal("Close did not get the slot after Release")
	}
}
