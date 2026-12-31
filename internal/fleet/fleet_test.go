package fleet

import (
	"context"
	"testing"
	"time"
)

func TestOnlyReasonableOrdersPass(t *testing.T) {
	for _, o := range []Order{{Do: "explode"}, {Do: "slow", Amount: 99999}, {Do: "fail", Amount: -1}, {Do: "crash", Seconds: 3600},
		{Service: "swarm", Do: "bots", Amount: 1e6}, {Service: "canvas", Do: "bots", Amount: 5}, {Service: "swarm", Do: "crash"}} {
		if o.Check() == nil {
			t.Errorf("%+v was accepted", o)
		}
	}
	if err := (Order{Service: "shop", Do: "slow", Amount: 500, Seconds: 20}).Check(); err != nil {
		t.Error(err)
	}
}

func TestFaultsEndByThemselves(t *testing.T) {
	var none *Faults
	if none.Delay() != 0 || none.Fail() {
		t.Error("no faults should mean no faults")
	}
	f := &Faults{}
	f.set(Order{Do: "slow", Amount: 50, Seconds: 1})
	f.set(Order{Do: "fail", Amount: 100, Seconds: 1})
	if f.Delay() != 50*time.Millisecond || !f.Fail() {
		t.Error("the faults did not start")
	}
	if _, err := f.Interceptor(context.Background(), nil, nil, nil); err == nil {
		t.Error("the call should have failed")
	}
	f.till = time.Now().Add(-time.Millisecond)
	if f.Delay() != 0 || f.Fail() {
		t.Error("the faults did not end")
	}
}
