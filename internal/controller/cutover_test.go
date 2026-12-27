package controller

import (
	"context"
	"errors"
	"testing"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	corev1 "k8s.io/api/core/v1"
)

func TestCutover(t *testing.T) {
	for _, name := range []string{"unknown", "pending", "claim", "binding", "partial", "network", "foreign", "empty"} {
		t.Run(name, func(t *testing.T) {
			f, m := claimFixture(t)
			check := func(context.Context) error { return nil }
			switch name {
			case "pending":
				f.r.pendingStops = map[incus.Reservation]lbapi.EmergencyStop{{VIP: vipA}: {}}
			case "claim":
				if err := f.k.Create(f.ctx, proposal("old", nil)); err != nil {
					t.Fatal(err)
				}
			case "binding":
				f.edit(func(s *corev1.Service) {
					if s.Annotations == nil {
						s.Annotations = map[string]string{}
					}
					s.Annotations[lbapi.BindingAnnotation] = "unknown"
				})
			case "partial":
				f.r.Reader = unavailableServiceInventory{f.r.Reader}
			case "network":
				check = func(context.Context) error { return context.DeadlineExceeded }
			case "foreign":
				check = func(context.Context) error { return errors.New("foreign mark") }
			}
			before := f.get().ResourceVersion
			err := f.r.CheckCutover(f.ctx, name != "unknown", check)
			if (err == nil) != (name == "empty") || len(m.lbs) != 0 || before != f.get().ResourceVersion {
				t.Fatal(name, err)
			}
		})
	}
}
