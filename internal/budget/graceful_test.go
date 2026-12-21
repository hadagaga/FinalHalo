package budget

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestGracefulAdmission(t *testing.T) {
	p, clock := newTestPool(t, nil)
	defer p.Close()
	e, err := p.Grant(Lease{Tokens: 500, Seconds: 10}, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.RequestGraceful(2); !errors.Is(err, ErrStaleVersion) {
		t.Fatal(err)
	}
	snap, err := e.RequestGraceful(1)
	if err != nil || !snap.Graceful || snap.Version != 2 {
		t.Fatal(snap, err)
	}
	if _, err = e.Withdraw(2); err == nil {
		t.Fatal("withdraw")
	}
	if _, err = e.Extend(2, Lease{Tokens: 100}); err == nil {
		t.Fatal("extend")
	}
	if _, err = e.AdmitTools(1); err == nil {
		t.Fatal("tool admitted")
	}
	if _, err = e.AdmitRequest(context.Background()); !errors.Is(err, ErrNeedWait) {
		t.Fatal(err)
	}
	ctx := WithHandoff(t.Context())
	ticket, err := e.AdmitRequest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ticket.Settle(Usage{Known: true})
	if _, err = e.AdmitRequest(ctx); err == nil {
		t.Fatal("second request")
	}
	if _, err = e.Cancel(2); err != nil {
		t.Fatal(err)
	}
	e, err = p.Grant(Lease{Tokens: 500, Seconds: 10}, 1, 3)
	if err != nil {
		t.Fatal(err)
	}
	clock.Add(11 * time.Second)
	if _, err = e.RequestGraceful(1); err == nil {
		t.Fatal("expired lease")
	}
	inv(t, p)
}
