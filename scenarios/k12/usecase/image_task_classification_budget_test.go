package usecase

import (
	"context"
	"github.com/hexagon-codes/hexclaw/scenarios/k12"
	"testing"
)

func TestImageTaskClassificationWindowIsIndependent(t *testing.T) {
	c, _ := newImageTaskCoordinatorForTest(t, &imageTaskClassifierStub{})
	c.ResolveRoute = func(req k12.ImageTaskRouteSnapshot) (k12.ImageTaskRouteSnapshot, error) {
		rt, err := imageTaskRouteForTest(req)
		rt.TimeoutMS = 120000
		return rt, err
	}
	in := testCreateImageTaskInput()
	v, ok, err := c.Create(context.Background(), in)
	if err != nil || !ok {
		t.Fatal(err)
	}
	stored, err := c.Get(context.Background(), in.AgentName, v.Dispatch.DispatchID)
	if err != nil {
		t.Fatal(err)
	}
	d := stored.Dispatch
	if d.ClassificationRouteSnapshot.TimeoutMS != 240000 || d.RoutePolicySnapshot.TimeoutMS != 120000 || d.AutomaticBudgetSeconds != k12.ImageTaskAutomaticBudgetSeconds {
		t.Fatalf("classification=%d policy=%d budget=%d", d.ClassificationRouteSnapshot.TimeoutMS, d.RoutePolicySnapshot.TimeoutMS, d.AutomaticBudgetSeconds)
	}
}
