// Package clean is testdata input for checktriggerreattribution self-tests:
// it uses pkg/store without re-attributing triggers or mutating ceilings.
package clean

import (
	"context"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func pauseOnly(ctx context.Context, ts store.TriggerStore, tr *store.Trigger, fields store.TriggerFieldMask, prev int) error {
	return ts.UpdateTrigger(ctx, tr, fields, prev, true, nil)
}

func readCeiling(tr *store.Trigger) store.EffectCeiling {
	return tr.AuthorityCeiling
}

type unrelatedStruct struct {
	InitiatorAttribution int
	AuthorityCeiling     int
}

func writeUnrelatedStruct(u *unrelatedStruct) {
	u.InitiatorAttribution = 1
	u.AuthorityCeiling = 2
}
