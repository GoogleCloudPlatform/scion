// Package violates is testdata input for checktriggerreattribution self-tests.
package violates

import (
	"context"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type triggerAlias = store.Trigger

func methodValueSink(ctx context.Context, ts store.TriggerStore, tr *store.Trigger, fields store.TriggerFieldMask, prev int, attr store.InitiatorAttribution) error {
	up := ts.UpdateTrigger
	return up(ctx, tr, fields, prev, true, &attr)
}

func subfieldCeilingWrite(tr *store.Trigger) {
	tr.AuthorityCeiling.Kind = store.EffectCeilingPrincipal
}

func promotedAttributionWrite(tr *store.Trigger) {
	tr.InitiatorPrincipalID = "spoofed"
	tr.AuthorizationRevision++
}

func copyCeilingPermissionIDs(tr *store.Trigger, src []string) {
	copy(tr.AuthorityCeiling.PermissionIDs, src)
}

func aliasCompositeLit(tr *store.Trigger, ceiling store.EffectCeiling) {
	*tr = triggerAlias{ID: tr.ID, AuthorityCeiling: ceiling}
}

func genericTypeParamSink[F ~func(context.Context, *store.Trigger, store.TriggerFieldMask, int, bool, *store.InitiatorAttribution) error](
	up F, ctx context.Context, tr *store.Trigger, fields store.TriggerFieldMask, prev int, attr store.InitiatorAttribution,
) error {
	return up(ctx, tr, fields, prev, true, &attr)
}

type ReattributeDeps interface {
	ReattributeInitiator(ctx context.Context, prev store.InitiatorAttribution) store.InitiatorAttribution
}

func ifaceReattribCall(ctx context.Context, d ReattributeDeps, tr *store.Trigger) {
	_ = d.ReattributeInitiator(ctx, tr.InitiatorAttribution)
}
