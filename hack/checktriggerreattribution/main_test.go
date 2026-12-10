// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/packages"
)

// memoryGuardImporter resolves synthetic packages for in-memory type-checked
// self-tests without invoking the Go toolchain or touching disk.
type memoryGuardImporter map[string]*types.Package

func (m memoryGuardImporter) Import(path string) (*types.Package, error) {
	if pkg, ok := m[path]; ok {
		return pkg, nil
	}
	return nil, fmt.Errorf("unexpected import %q in guard self-test", path)
}

func typeCheckSelfTestPackages(t *testing.T, hubFiles map[string]string, subpkgFiles map[string]map[string]string) ([]checkedTriggerGuardPackage, triggerReattributionTargets) {
	t.Helper()
	fset := token.NewFileSet()

	checkMemPkg := func(pkgPath, pkgName string, imp types.Importer, srcs map[string]string) (*types.Package, *types.Info, map[string]*ast.File) {
		t.Helper()
		fileMap := make(map[string]*ast.File, len(srcs))
		fileList := make([]*ast.File, 0, len(srcs))
		paths := make([]string, 0, len(srcs))
		for p := range srcs {
			paths = append(paths, p)
		}
		sort.Strings(paths)
		for _, p := range paths {
			f, err := parser.ParseFile(fset, p, srcs[p], 0)
			require.NoError(t, err, "parse %s", p)
			fileMap[p] = f
			fileList = append(fileList, f)
		}
		info := &types.Info{
			Types:      make(map[ast.Expr]types.TypeAndValue),
			Defs:       make(map[*ast.Ident]types.Object),
			Uses:       make(map[*ast.Ident]types.Object),
			Selections: make(map[*ast.SelectorExpr]*types.Selection),
		}
		cfg := types.Config{Importer: imp}
		pkg, err := cfg.Check(pkgPath, fset, fileList, info)
		require.NoError(t, err, "type-check %s (%s)", pkgPath, pkgName)
		return pkg, info, fileMap
	}

	imp := memoryGuardImporter{}
	ctxPkg, _, _ := checkMemPkg("context", "context", imp, map[string]string{
		"context.go": `package context
type Context interface{}
`,
	})
	imp["context"] = ctxPkg

	storePkg, _, _ := checkMemPkg(storePkgPath, "store", imp, map[string]string{
		"trigger_store.go": `package store
import "context"
type EffectCeilingKind string
const EffectCeilingPrincipal EffectCeilingKind = "principal"
type EffectCeiling struct {
	Kind          EffectCeilingKind
	PermissionIDs []string
}
type InitiatorAttribution struct {
	AuthorizationRevision int
	InitiatorPrincipalID  string
}
type TriggerFieldMask struct{}
type Trigger struct {
	ID               string
	AuthorityCeiling EffectCeiling
	InitiatorAttribution
}
type Schedule struct {
	ID               string
	AuthorityCeiling EffectCeiling
	InitiatorAttribution
}
type TriggerStore interface {
	UpdateTrigger(ctx context.Context, tr *Trigger, fields TriggerFieldMask, prevRevision int, prevRevisionKnown bool, attribution *InitiatorAttribution) error
}
`,
	})
	imp[storePkgPath] = storePkg

	// Base scheduler scaffolding shared by self-tests so planted snippets in
	// pkg/hub/scheduler stay concise and resolve scheduler.Deps.ReattributeInitiator.
	mergedSched := map[string]string{
		"scheduler/_stub_base.go": `package scheduler
import (
	"context"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)
type Deps interface {
	ReattributeInitiator(ctx context.Context, prev store.InitiatorAttribution) store.InitiatorAttribution
}
type Service struct {
	d Deps
}
`,
	}
	if extraSched, ok := subpkgFiles["scheduler"]; ok {
		for k, v := range extraSched {
			mergedSched[k] = v
		}
	}
	schedPkg, schedInfo, schedAST := checkMemPkg(schedulerPkgPath, "scheduler", imp, mergedSched)
	delete(schedAST, "scheduler/_stub_base.go")
	imp[schedulerPkgPath] = schedPkg

	// Base triggerhandlers scaffolding shared by self-tests so planted snippets in
	// pkg/hub/triggerhandlers stay concise and resolve triggerhandlers.Deps.ReattributeInitiator
	// and (Service).ReattributeTriggerRevision.
	mergedTrig := map[string]string{
		"triggerhandlers/_stub_base.go": `package triggerhandlers
import (
	"context"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)
type Deps interface {
	ReattributeInitiator(ctx context.Context, prev store.InitiatorAttribution) store.InitiatorAttribution
}
type Service struct {
	d Deps
}
func (svc Service) ReattributeTriggerRevision(tr *store.Trigger, ceiling store.EffectCeiling) (store.InitiatorAttribution, bool) {
	return store.InitiatorAttribution{}, true
}
`,
	}
	if extraTrig, ok := subpkgFiles["triggerhandlers"]; ok {
		for k, v := range extraTrig {
			mergedTrig[k] = v
		}
	}
	trigPkg, trigInfo, trigAST := checkMemPkg(triggerHandlersPkgPath, "triggerhandlers", imp, mergedTrig)
	delete(trigAST, "triggerhandlers/_stub_base.go")
	imp[triggerHandlersPkgPath] = trigPkg

	// Base hub scaffolding shared by self-tests so planted snippets stay concise.
	mergedHub := map[string]string{
		"_stub_base.go": `package hub
import (
	"context"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/scheduler"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/triggerhandlers"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)
type Server struct{}
func reattributeInitiator(ctx context.Context, prev store.InitiatorAttribution) store.InitiatorAttribution {
	return prev
}
func newInitiatorAttribution(ctx context.Context) store.InitiatorAttribution {
	return store.InitiatorAttribution{}
}
func (s *Server) triggerSvc() triggerService {
	return triggerService{}
}
type triggerServiceDeps = triggerhandlers.Deps
type triggerService = triggerhandlers.Service
type triggerDeps struct {
	s *Server
}
type schedulerServiceDeps = scheduler.Deps
type schedulerService = scheduler.Service
type schedulerDeps struct {
	s *Server
}
`,
	}
	for k, v := range hubFiles {
		mergedHub[k] = v
	}

	hubPkg, hubInfo, hubAST := checkMemPkg(hubPkgPath, "hub", imp, mergedHub)
	delete(hubAST, "_stub_base.go")

	checked := []checkedTriggerGuardPackage{
		{
			fset:  fset,
			pkg:   hubPkg,
			info:  hubInfo,
			files: hubAST,
		},
		{
			fset:  fset,
			pkg:   schedPkg,
			info:  schedInfo,
			files: schedAST,
		},
		{
			fset:  fset,
			pkg:   trigPkg,
			info:  trigInfo,
			files: trigAST,
		},
	}
	pkgsByPath := map[string]*types.Package{
		hubPkgPath:             hubPkg,
		schedulerPkgPath:       schedPkg,
		triggerHandlersPkgPath: trigPkg,
	}

	subPkgNames := make([]string, 0, len(subpkgFiles))
	for name := range subpkgFiles {
		if name == "scheduler" || name == "triggerhandlers" {
			continue
		}
		subPkgNames = append(subPkgNames, name)
	}
	sort.Strings(subPkgNames)
	for _, sub := range subPkgNames {
		spPath := hubPkgPath + "/" + sub
		sp, si, sa := checkMemPkg(spPath, sub, imp, subpkgFiles[sub])
		pkgsByPath[spPath] = sp
		checked = append(checked, checkedTriggerGuardPackage{
			fset:  fset,
			pkg:   sp,
			info:  si,
			files: sa,
		})
	}

	targets, err := resolveTriggerReattributionTargets(storePkg, pkgsByPath, defaultTriggerReattributionTargetSpecs(), true)
	require.NoError(t, err)
	return checked, targets
}

// TestTriggerReattributionGuard_SelfTests verifies that the type-aware guard
// catches every planted violation shape from review 3 (R1 + O1: m1, m2, m3a/b/c,
// subpackage sink, stale allow-list), ptone/scion#9990 (p7 method value /
// method expression / indirect sink call, p10 package-level var alias, p11
// package-level func literal, p13 type-alias struct literal, p14 same-named
// method on another receiver), and #9990 review-1 (O1 sub-field writes, O2
// stale checks across all three tables + sink-helper requirement, O3 generic
// function-typed type parameter), while accepting legitimate create-path
// literals, guarded updates, and nil-attribution updates.
func TestTriggerReattributionGuard_SelfTests(t *testing.T) {
	t.Run("R1_m1_trigger_reattribution_inside_handlers_schedules_outside_allowlist", func(t *testing.T) {
		checked, targets := typeCheckSelfTestPackages(t, nil, map[string]map[string]string{
			"scheduler": {
				"scheduler/handlers_schedules.go": `package scheduler
import (
	"context"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)
func (svc Service) UpdateSchedule(ctx context.Context, schedule *store.Schedule, ceiling store.EffectCeiling) {
	schedule.AuthorityCeiling = ceiling
	_ = svc.d.ReattributeInitiator(ctx, schedule.InitiatorAttribution)
}
func (svc Service) sneakyTriggerHelper(ctx context.Context, tr *store.Trigger, ceiling store.EffectCeiling) {
	tr.AuthorityCeiling = ceiling
	_ = svc.d.ReattributeInitiator(ctx, tr.InitiatorAttribution)
}`,
			},
		})
		violations := checkTriggerReattributionPackages(checked, targets, defaultTriggerReattributionAllowLists(), false)
		require.Len(t, violations, 2, "must flag both lines in non-allowlisted function inside scheduler/handlers_schedules.go: %v", violations)
		assert.Contains(t, violations[0], "scheduler/handlers_schedules.go:(Service).sneakyTriggerHelper")
		assert.Contains(t, violations[1], "scheduler/handlers_schedules.go:(Service).sneakyTriggerHelper")
	})

	t.Run("O1_m2_function_value_alias_of_reattributeInitiator", func(t *testing.T) {
		checked, targets := typeCheckSelfTestPackages(t, map[string]string{
			"handlers_triggers.go": `package hub
import (
	"context"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)
func (s *Server) aliasedReattrib(ctx context.Context, tr *store.Trigger) {
	f := reattributeInitiator
	_ = f(ctx, tr.InitiatorAttribution)
}`,
		}, nil)
		violations := checkTriggerReattributionPackages(checked, targets, defaultTriggerReattributionAllowLists(), false)
		require.NotEmpty(t, violations, "must catch function-value alias of reattributeInitiator")
		assert.Contains(t, violations[0], "reattributeInitiator")
	})

	t.Run("O1_m3a_pointer_write_to_AuthorityCeiling", func(t *testing.T) {
		checked, targets := typeCheckSelfTestPackages(t, map[string]string{
			"handlers_triggers.go": `package hub
import "github.com/GoogleCloudPlatform/scion/pkg/store"
func (s *Server) pointerCeilingWrite(tr *store.Trigger, ceiling store.EffectCeiling) {
	p := &tr.AuthorityCeiling
	*p = ceiling
}`,
		}, nil)
		violations := checkTriggerReattributionPackages(checked, targets, defaultTriggerReattributionAllowLists(), false)
		require.NotEmpty(t, violations, "must catch address-of .AuthorityCeiling pointer alias")
		assert.Contains(t, violations[0], "address-of .AuthorityCeiling")
	})

	t.Run("O1_m3b_composite_literal_AuthorityCeiling_on_existing_trigger", func(t *testing.T) {
		checked, targets := typeCheckSelfTestPackages(t, map[string]string{
			"handlers_triggers.go": `package hub
import "github.com/GoogleCloudPlatform/scion/pkg/store"
func (s *Server) overwriteTriggerStruct(tr *store.Trigger, ceiling store.EffectCeiling) {
	*tr = store.Trigger{ID: tr.ID, AuthorityCeiling: ceiling}
}`,
		}, nil)
		violations := checkTriggerReattributionPackages(checked, targets, defaultTriggerReattributionAllowLists(), false)
		require.NotEmpty(t, violations, "must catch store.Trigger composite literal setting AuthorityCeiling outside create paths")
		assert.Contains(t, violations[0], "composite literal sets AuthorityCeiling")
	})

	t.Run("O1_m3c_manual_attribution_and_UpdateTrigger_sink", func(t *testing.T) {
		checked, targets := typeCheckSelfTestPackages(t, map[string]string{
			"handlers_triggers.go": `package hub
import (
	"context"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)
func (s *Server) manualReattribSink(ctx context.Context, tx store.TriggerStore, tr *store.Trigger, fields store.TriggerFieldMask, prev int) {
	a := newInitiatorAttribution(ctx)
	a.AuthorizationRevision = prev + 1
	_ = tx.UpdateTrigger(ctx, tr, fields, prev, true, &a)
}`,
		}, nil)
		violations := checkTriggerReattributionPackages(checked, targets, defaultTriggerReattributionAllowLists(), false)
		require.NotEmpty(t, violations, "must catch UpdateTrigger with non-nil attribution without reattributeTriggerRevision")
		assert.Contains(t, violations[0], "UpdateTrigger with non-nil attribution")
	})

	t.Run("O1_sink_in_subpackage_caught", func(t *testing.T) {
		checked, targets := typeCheckSelfTestPackages(t, nil, map[string]map[string]string{
			"trigger": {
				"trigger/sneaky.go": `package trigger
import (
	"context"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)
func subpkgSink(ctx context.Context, ts store.TriggerStore, tr *store.Trigger, fields store.TriggerFieldMask, prev int, attr store.InitiatorAttribution) {
	_ = ts.UpdateTrigger(ctx, tr, fields, prev, true, &attr)
}`,
			},
		})
		violations := checkTriggerReattributionPackages(checked, targets, defaultTriggerReattributionAllowLists(), false)
		require.NotEmpty(t, violations, "must catch UpdateTrigger with non-nil attribution in subpackage")
		assert.Contains(t, violations[0], "trigger/sneaky.go:subpkgSink")
	})

	t.Run("O2_p7_method_value_of_UpdateTrigger_sink", func(t *testing.T) {
		checked, targets := typeCheckSelfTestPackages(t, map[string]string{
			"handlers_triggers.go": `package hub
import (
	"context"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)
func (s *Server) methodValueSink(ctx context.Context, ts store.TriggerStore, tr *store.Trigger, fields store.TriggerFieldMask, prev int, attr store.InitiatorAttribution) {
	up := ts.UpdateTrigger
	_ = up(ctx, tr, fields, prev, true, &attr)
}
func (s *Server) methodExprValueSink(ctx context.Context, ts store.TriggerStore, tr *store.Trigger, fields store.TriggerFieldMask, prev int, attr store.InitiatorAttribution) {
	me := store.TriggerStore.UpdateTrigger
	_ = me(ts, ctx, tr, fields, prev, true, &attr)
}
func (s *Server) indirectFuncParamSink(ctx context.Context, up func(context.Context, *store.Trigger, store.TriggerFieldMask, int, bool, *store.InitiatorAttribution) error, tr *store.Trigger, fields store.TriggerFieldMask, prev int, attr store.InitiatorAttribution) {
	_ = up(ctx, tr, fields, prev, true, &attr)
}`,
		}, nil)
		violations := checkTriggerReattributionPackages(checked, targets, defaultTriggerReattributionAllowLists(), false)
		joined := strings.Join(violations, "\n")
		assert.Contains(t, joined, "non-call selection of UpdateTrigger sink in handlers_triggers.go:(*Server).methodValueSink")
		assert.Contains(t, joined, "UpdateTrigger with non-nil attribution in handlers_triggers.go:(*Server).methodValueSink")
		assert.Contains(t, joined, "non-call selection of UpdateTrigger sink in handlers_triggers.go:(*Server).methodExprValueSink")
		assert.Contains(t, joined, "UpdateTrigger with non-nil attribution in handlers_triggers.go:(*Server).methodExprValueSink")
		assert.Contains(t, joined, "UpdateTrigger with non-nil attribution in handlers_triggers.go:(*Server).indirectFuncParamSink")
	})

	t.Run("O2_p10_package_level_var_alias_of_reattributeInitiator", func(t *testing.T) {
		checked, targets := typeCheckSelfTestPackages(t, map[string]string{
			"handlers_triggers.go": `package hub
var sneakyReattribAlias = reattributeInitiator
`,
		}, nil)
		violations := checkTriggerReattributionPackages(checked, targets, defaultTriggerReattributionAllowLists(), false)
		require.Len(t, violations, 1, "must catch package-level var alias of reattributeInitiator: %v", violations)
		assert.Contains(t, violations[0], "handlers_triggers.go:var:sneakyReattribAlias")
		assert.Contains(t, violations[0], "reattributeInitiator")
	})

	t.Run("O2_p11_package_level_func_literal_writes_AuthorityCeiling", func(t *testing.T) {
		checked, targets := typeCheckSelfTestPackages(t, map[string]string{
			"handlers_triggers.go": `package hub
import "github.com/GoogleCloudPlatform/scion/pkg/store"
var sneakyCeilingWriter = func(tr *store.Trigger, c store.EffectCeiling) {
	tr.AuthorityCeiling = c
}
`,
		}, nil)
		violations := checkTriggerReattributionPackages(checked, targets, defaultTriggerReattributionAllowLists(), false)
		require.Len(t, violations, 1, "must catch package-level func literal writing .AuthorityCeiling: %v", violations)
		assert.Contains(t, violations[0], "handlers_triggers.go:var:sneakyCeilingWriter")
		assert.Contains(t, violations[0], "write to .AuthorityCeiling")
	})

	t.Run("O2_p13_type_alias_composite_literal_of_store_Trigger", func(t *testing.T) {
		checked, targets := typeCheckSelfTestPackages(t, map[string]string{
			"handlers_triggers.go": `package hub
import "github.com/GoogleCloudPlatform/scion/pkg/store"
type triggerAlias = store.Trigger
func (s *Server) aliasLiteralOverwrite(tr *store.Trigger, ceiling store.EffectCeiling) {
	*tr = triggerAlias{ID: tr.ID, AuthorityCeiling: ceiling}
}`,
		}, nil)
		violations := checkTriggerReattributionPackages(checked, targets, defaultTriggerReattributionAllowLists(), false)
		require.Len(t, violations, 1, "must catch composite literal through a type alias of store.Trigger: %v", violations)
		assert.Contains(t, violations[0], "handlers_triggers.go:(*Server).aliasLiteralOverwrite")
		assert.Contains(t, violations[0], "composite literal sets AuthorityCeiling")
	})

	t.Run("O2_p14_same_named_method_on_different_receiver_in_handlers_schedules", func(t *testing.T) {
		checked, targets := typeCheckSelfTestPackages(t, nil, map[string]map[string]string{
			"scheduler": {
				"scheduler/handlers_schedules.go": `package scheduler
import (
	"context"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)
type otherReceiver struct{ d Deps }
func (svc Service) UpdateSchedule(ctx context.Context, schedule *store.Schedule, ceiling store.EffectCeiling) {
	schedule.AuthorityCeiling = ceiling
	_ = svc.d.ReattributeInitiator(ctx, schedule.InitiatorAttribution)
}
func (o otherReceiver) UpdateSchedule(ctx context.Context, tr *store.Trigger, ceiling store.EffectCeiling) {
	tr.AuthorityCeiling = ceiling
	_ = o.d.ReattributeInitiator(ctx, tr.InitiatorAttribution)
}`,
			},
		})
		violations := checkTriggerReattributionPackages(checked, targets, defaultTriggerReattributionAllowLists(), false)
		require.Len(t, violations, 2, "must flag same-named method on non-Service receiver in scheduler/handlers_schedules.go: %v", violations)
		assert.Contains(t, violations[0], "scheduler/handlers_schedules.go:(otherReceiver).UpdateSchedule")
		assert.Contains(t, violations[1], "scheduler/handlers_schedules.go:(otherReceiver).UpdateSchedule")
	})

	t.Run("R1_review1_O1_subfield_writes_to_AuthorityCeiling_and_InitiatorAttribution", func(t *testing.T) {
		checked, targets := typeCheckSelfTestPackages(t, map[string]string{
			"handlers_triggers.go": `package hub
import "github.com/GoogleCloudPlatform/scion/pkg/store"
func (s *Server) updateTrigger(tr *store.Trigger, src []string) {
	tr.AuthorityCeiling.Kind = store.EffectCeilingPrincipal
	tr.AuthorityCeiling.PermissionIDs = append(tr.AuthorityCeiling.PermissionIDs, "admin")
	copy(tr.AuthorityCeiling.PermissionIDs, src)
	p := &tr.AuthorityCeiling.PermissionIDs
	_ = p
	tr.InitiatorAttribution.InitiatorPrincipalID = "spoofed"
	tr.InitiatorAttribution.AuthorizationRevision++
	q := &tr.InitiatorAttribution.AuthorizationRevision
	_ = q
}`,
		}, nil)
		violations := checkTriggerReattributionPackages(checked, targets, defaultTriggerReattributionAllowLists(), false)
		require.Len(t, violations, 7, "must flag all 7 sub-field mutations/copy/address-ofs: %v", violations)
		joined := strings.Join(violations, "\n")
		assert.Contains(t, joined, "write to .AuthorityCeiling in handlers_triggers.go:(*Server).updateTrigger")
		assert.Contains(t, joined, "copy into .AuthorityCeiling in handlers_triggers.go:(*Server).updateTrigger")
		assert.Contains(t, joined, "address-of .AuthorityCeiling in handlers_triggers.go:(*Server).updateTrigger")
		assert.Contains(t, joined, "write to .InitiatorAttribution in handlers_triggers.go:(*Server).updateTrigger")
		assert.Contains(t, joined, "address-of .InitiatorAttribution in handlers_triggers.go:(*Server).updateTrigger")
	})

	t.Run("R2_O5_promoted_embedded_InitiatorAttribution_writes", func(t *testing.T) {
		checked, targets := typeCheckSelfTestPackages(t, map[string]string{
			"handlers_triggers.go": `package hub
import "github.com/GoogleCloudPlatform/scion/pkg/store"
func (s *Server) updateTrigger(tr *store.Trigger) {
	tr.InitiatorPrincipalID = "spoofed"
	tr.AuthorizationRevision++
	p := &tr.AuthorizationRevision
	_ = p
}`,
		}, nil)
		violations := checkTriggerReattributionPackages(checked, targets, defaultTriggerReattributionAllowLists(), false)
		require.Len(t, violations, 3, "must flag promoted writes and address-of through embedded InitiatorAttribution: %v", violations)
		joined := strings.Join(violations, "\n")
		assert.Contains(t, joined, "write to .InitiatorAttribution in handlers_triggers.go:(*Server).updateTrigger")
		assert.Contains(t, joined, "address-of .InitiatorAttribution in handlers_triggers.go:(*Server).updateTrigger")
	})

	t.Run("R2_O7_unrelated_struct_field_names_not_flagged", func(t *testing.T) {
		checked, targets := typeCheckSelfTestPackages(t, map[string]string{
			"handlers_triggers.go": `package hub
type unrelated struct {
	InitiatorAttribution int
	AuthorityCeiling     int
}
func (s *Server) touchUnrelated(u *unrelated) {
	u.InitiatorAttribution = 1
	u.InitiatorAttribution++
	p := &u.InitiatorAttribution
	u.AuthorityCeiling = 2
	q := &u.AuthorityCeiling
	_, _ = p, q
}`,
		}, nil)
		violations := checkTriggerReattributionPackages(checked, targets, defaultTriggerReattributionAllowLists(), false)
		assert.Empty(t, violations, "unrelated struct fields named InitiatorAttribution/AuthorityCeiling must not be flagged")
	})

	t.Run("R1_review1_O3_generic_func_type_param_sink", func(t *testing.T) {
		checked, targets := typeCheckSelfTestPackages(t, map[string]string{
			"handlers_triggers.go": `package hub
import (
	"context"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)
func genericSink[F ~func(context.Context, *store.Trigger, store.TriggerFieldMask, int, bool, *store.InitiatorAttribution) error](
	up F, ctx context.Context, tr *store.Trigger, fields store.TriggerFieldMask, prev int, attr store.InitiatorAttribution,
) {
	_ = up(ctx, tr, fields, prev, true, &attr)
}`,
		}, nil)
		violations := checkTriggerReattributionPackages(checked, targets, defaultTriggerReattributionAllowLists(), false)
		require.Len(t, violations, 1, "must catch call through generic function-typed type parameter: %v", violations)
		assert.Contains(t, violations[0], "UpdateTrigger with non-nil attribution in handlers_triggers.go:genericSink")
	})

	t.Run("R1_stale_allowlist_entry_fails", func(t *testing.T) {
		checked, targets := typeCheckSelfTestPackages(t, nil, map[string]map[string]string{
			"scheduler": {
				"scheduler/handlers_schedules.go": `package scheduler
func (svc Service) UpdateSchedule() {
	// no longer re-attributes
}`,
			},
		})
		violations := checkTriggerReattributionPackages(checked, targets, defaultTriggerReattributionAllowLists(), true)
		require.NotEmpty(t, violations, "must fail when allow-list entries are missing or no longer re-attribute")
		joined := strings.Join(violations, "\n")
		assert.Contains(t, joined, "stale reattribAllowed allow-list entry scheduler/handlers_schedules.go:(Service).UpdateSchedule")
		assert.Contains(t, joined, "stale reattribAllowed allow-list entry scheduler/handlers_schedules.go:(Service).ResumeSchedule")
		assert.Contains(t, joined, "stale reattribAllowed allow-list entry deps_scheduler.go:(schedulerDeps).ReattributeInitiator")
	})

	t.Run("R1_review1_O2_stale_all_tables_and_sink_without_helper", func(t *testing.T) {
		// Adopted from review-1 probe (kills mutants m5, m6, m7):
		// allow-listed UpdateTriggerCore without calling ReattributeTriggerRevision
		// must still be flagged, and stale entries in triggerCeilingLiteralAllowed
		// and triggerUpdateWithAttrAllowed must be reported.
		checked, targets := typeCheckSelfTestPackages(t, nil, map[string]map[string]string{
			"triggerhandlers": {
				"triggerhandlers/handlers_triggers.go": `package triggerhandlers
import (
	"context"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)
func (svc Service) UpdateTriggerCore(ctx context.Context, tx store.TriggerStore, tr *store.Trigger, fields store.TriggerFieldMask, prev int, a store.InitiatorAttribution) {
	_ = tx.UpdateTrigger(ctx, tr, fields, prev, true, &a)
}`,
			},
		})
		violations := checkTriggerReattributionPackages(checked, targets, defaultTriggerReattributionAllowLists(), true)
		joined := strings.Join(violations, "\n")
		for _, want := range []string{
			"UpdateTrigger with non-nil attribution in triggerhandlers/handlers_triggers.go:(Service).UpdateTriggerCore",
			"stale triggerCeilingLiteralAllowed allow-list entry triggerhandlers/handlers_triggers.go:(Service).CreateTriggerCore",
			"stale triggerUpdateWithAttrAllowed allow-list entry triggerhandlers/handlers_triggers.go:(Service).UpdateTriggerCore",
			"stale triggerUpdateWithAttrAllowed allow-list entry triggerhandlers/handlers_triggers.go:(Service).ResumeTriggerCore",
		} {
			assert.Contains(t, joined, want)
		}
	})

	t.Run("positive_controls_create_literals_and_nil_UpdateTrigger_allowed", func(t *testing.T) {
		checked, targets := typeCheckSelfTestPackages(t, nil, map[string]map[string]string{
			"triggerhandlers": {
				"triggerhandlers/handlers_triggers.go": `package triggerhandlers
import (
	"context"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)
func (svc Service) CreateTriggerCore(id string, ceiling store.EffectCeiling) {
	_ = &store.Trigger{ID: id, AuthorityCeiling: ceiling}
}
func (svc Service) UpdateTriggerCore(ctx context.Context, tx store.TriggerStore, tr *store.Trigger, fields store.TriggerFieldMask, prev int, ceiling store.EffectCeiling) {
	attr, _ := svc.ReattributeTriggerRevision(tr, ceiling)
	_ = tx.UpdateTrigger(ctx, tr, fields, prev, true, &attr)
}`,
				"triggerhandlers/trigger_creator_pause.go": `package triggerhandlers
import (
	"context"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)
func (svc Service) PauseTriggerWithReason(ctx context.Context, ts store.TriggerStore, tr store.Trigger, fields store.TriggerFieldMask, prev int) {
	_ = ts.UpdateTrigger(ctx, &tr, fields, prev, true, nil)
}`,
			},
		})
		violations := checkTriggerReattributionPackages(checked, targets, defaultTriggerReattributionAllowLists(), false)
		assert.Empty(t, violations, "legitimate create literal, guarded UpdateTriggerCore, and nil-attr UpdateTrigger must pass")
	})

	t.Run("P2c_iface_method_call_outside_allowlist_flagged", func(t *testing.T) {
		checked, targets := typeCheckSelfTestPackages(t, nil, map[string]map[string]string{
			"scheduler": {
				"scheduler/handlers_schedules.go": `package scheduler
import (
	"context"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)
func (svc Service) rogueScheduleHelper(ctx context.Context, schedule *store.Schedule) {
	_ = svc.d.ReattributeInitiator(ctx, schedule.InitiatorAttribution)
}`,
			},
		})
		violations := checkTriggerReattributionPackages(checked, targets, defaultTriggerReattributionAllowLists(), false)
		require.Len(t, violations, 1, "must flag iface method call outside allow-list: %v", violations)
		assert.Contains(t, violations[0], "Deps.ReattributeInitiator")
		assert.Contains(t, violations[0], "scheduler/handlers_schedules.go:(Service).rogueScheduleHelper")
	})

	t.Run("P2c_iface_method_value_alias_and_expr_flagged", func(t *testing.T) {
		checked, targets := typeCheckSelfTestPackages(t, nil, map[string]map[string]string{
			"scheduler": {
				"scheduler/handlers_schedules.go": `package scheduler
import (
	"context"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)
func (svc Service) aliasIfaceMethod(ctx context.Context, schedule *store.Schedule) {
	f := svc.d.ReattributeInitiator
	_ = f(ctx, schedule.InitiatorAttribution)
}
func (svc Service) methodExprIface(ctx context.Context, schedule *store.Schedule) {
	me := Deps.ReattributeInitiator
	_ = me(svc.d, ctx, schedule.InitiatorAttribution)
}`,
			},
		})
		violations := checkTriggerReattributionPackages(checked, targets, defaultTriggerReattributionAllowLists(), false)
		require.Len(t, violations, 2, "must flag both method value alias and method expression of iface method: %v", violations)
		joined := strings.Join(violations, "\n")
		assert.Contains(t, joined, "Deps.ReattributeInitiator in scheduler/handlers_schedules.go:(Service).aliasIfaceMethod")
		assert.Contains(t, joined, "Deps.ReattributeInitiator in scheduler/handlers_schedules.go:(Service).methodExprIface")
	})

	t.Run("P2c_allowlisted_scheduler_service_and_adapter_pass", func(t *testing.T) {
		checked, targets := typeCheckSelfTestPackages(t, map[string]string{
			"deps_scheduler.go": `package hub
import (
	"context"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)
func (d schedulerDeps) ReattributeInitiator(ctx context.Context, prev store.InitiatorAttribution) store.InitiatorAttribution {
	return reattributeInitiator(ctx, prev)
}`,
		}, map[string]map[string]string{
			"scheduler": {
				"scheduler/handlers_schedules.go": `package scheduler
import (
	"context"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)
func (svc Service) UpdateSchedule(ctx context.Context, schedule *store.Schedule) {
	_ = svc.d.ReattributeInitiator(ctx, schedule.InitiatorAttribution)
}
func (svc Service) ResumeSchedule(ctx context.Context, schedule *store.Schedule) {
	_ = svc.d.ReattributeInitiator(ctx, schedule.InitiatorAttribution)
}`,
			},
		})
		violations := checkTriggerReattributionPackages(checked, targets, defaultTriggerReattributionAllowLists(), false)
		assert.Empty(t, violations, "allow-listed scheduler.Service methods and schedulerDeps adapter must pass")
	})

	t.Run("P2c_missing_required_iface_row_exits_2", func(t *testing.T) {
		const violatesPkgPath = "github.com/GoogleCloudPlatform/scion/hack/checktriggerreattribution/testdata/violates"
		missingSpecs := []triggerReattributionTargetSpec{
			{pkgPath: violatesPkgPath, typeName: "ReattributeDeps", name: "DoesNotExist", kind: targetKindIfaceMethod, role: targetRoleShape1, required: true},
		}
		var stderr bytes.Buffer
		got := runWithTargetSpecs(".", []string{"./testdata/violates"}, missingSpecs, true, io.Discard, &stderr)
		assert.Equal(t, 2, got, "missing required iface target row must exit 2; stderr=%s", stderr.String())
		assert.Contains(t, stderr.String(), "ReattributeDeps.DoesNotExist")
	})

	t.Run("triggerhandlers_Deps_ReattributeInitiator_enforced_outside_allowlist", func(t *testing.T) {
		checked, targets := typeCheckSelfTestPackages(t, nil, map[string]map[string]string{
			"triggerhandlers": {
				"triggerhandlers/trigger_rules.go": `package triggerhandlers
import (
	"context"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)
func (svc Service) rogueTriggerHelper(ctx context.Context, tr *store.Trigger) {
	_ = svc.d.ReattributeInitiator(ctx, tr.InitiatorAttribution)
}
func (svc Service) aliasTriggerIface(ctx context.Context, tr *store.Trigger) {
	f := svc.d.ReattributeInitiator
	_ = f(ctx, tr.InitiatorAttribution)
}
func (svc Service) methodExprTriggerIface(ctx context.Context, tr *store.Trigger) {
	me := Deps.ReattributeInitiator
	_ = me(svc.d, ctx, tr.InitiatorAttribution)
}`,
			},
		})
		violations := checkTriggerReattributionPackages(checked, targets, defaultTriggerReattributionAllowLists(), false)
		require.Len(t, violations, 3, "must flag direct call, method value alias, and method expr of Deps.ReattributeInitiator in pkg/hub/triggerhandlers: %v", violations)
		joined := strings.Join(violations, "\n")
		assert.Contains(t, joined, "Deps.ReattributeInitiator in triggerhandlers/trigger_rules.go:(Service).rogueTriggerHelper")
		assert.Contains(t, joined, "Deps.ReattributeInitiator in triggerhandlers/trigger_rules.go:(Service).aliasTriggerIface")
		assert.Contains(t, joined, "Deps.ReattributeInitiator in triggerhandlers/trigger_rules.go:(Service).methodExprTriggerIface")
	})

	t.Run("triggerhandlers_Service_and_triggerDeps_allowlisted_pass", func(t *testing.T) {
		checked, targets := typeCheckSelfTestPackages(t, map[string]string{
			"deps_triggers.go": `package hub
import (
	"context"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)
func (d triggerDeps) ReattributeInitiator(ctx context.Context, prev store.InitiatorAttribution) store.InitiatorAttribution {
	return reattributeInitiator(ctx, prev)
}`,
		}, map[string]map[string]string{
			"triggerhandlers": {
				"triggerhandlers/trigger_rules.go": `package triggerhandlers
import (
	"context"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)
func (svc Service) allowedReattribBody(ctx context.Context, tr *store.Trigger, ceiling store.EffectCeiling) {
	_ = svc.d.ReattributeInitiator(ctx, tr.InitiatorAttribution)
}`,
			},
		})
		allow := defaultTriggerReattributionAllowLists()
		allow.reattribAllowed["triggerhandlers/trigger_rules.go"] = map[string]bool{"(Service).allowedReattribBody": true}
		violations := checkTriggerReattributionPackages(checked, targets, allow, false)
		assert.Empty(t, violations, "allow-listed triggerhandlers.Service helper and triggerDeps adapter must pass")
	})
}

// TestRunExitCodes verifies the CLI exit-code contract against real packages:
// findings give 1, a clean package gives 0, an empty selection gives 2, and
// --self-test passes from the module root.
func TestRunExitCodes(t *testing.T) {
	if testing.Short() {
		t.Skip("type-checks testdata packages")
	}
	for _, c := range []struct {
		pattern string
		want    int
	}{
		{"./testdata/violates", 1},
		{"./testdata/clean", 0},
		{".", 2}, // this package does not import pkg/store
	} {
		if got := run(".", []string{c.pattern}, io.Discard, io.Discard); got != c.want {
			t.Errorf("run(%s) = %d, want %d", c.pattern, got, c.want)
		}
	}
	if got := selfTest("../..", io.Discard); got != 0 {
		t.Errorf("selfTest = %d, want 0", got)
	}
}

func TestExcludedTestSupportPkg_ExactPathOnly(t *testing.T) {
	if !isExcludedTestSupportPkg("github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes") {
		t.Fatal("exact hubstorefakes import path must be excluded")
	}
	for _, other := range []string{
		"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakesx",
		"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes/sub",
		"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil",
		"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/other",
		"github.com/GoogleCloudPlatform/scion/pkg/hub",
	} {
		if isExcludedTestSupportPkg(other) {
			t.Errorf("package %q must NOT be excluded", other)
		}
	}

	// Prove that a synthetic sibling internal/ package with an UpdateTrigger
	// violation is still scanned and flagged.
	pkgs, targets := typeCheckSelfTestPackages(t, nil, map[string]map[string]string{
		"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakesx": {
			"internal/hubstorefakesx/bad.go": `package hubstorefakesx
import (
	"context"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)
func bypass(ctx context.Context, s store.TriggerStore, tr *store.Trigger, attr *store.InitiatorAttribution) error {
	return s.UpdateTrigger(ctx, tr, store.TriggerFieldMask{}, 1, true, attr)
}
`,
		},
	})
	violations := checkTriggerReattributionPackages(pkgs, targets, triggerReattributionAllowLists{}, false)
	if len(violations) == 0 {
		t.Fatal("expected sibling internal/hubstorefakesx violation to be flagged, got none")
	}
}

func TestVerifyExcludedTestSupportInAreaDAG_Tripwire(t *testing.T) {
	// Pass case: real repo hack/areadag/dag.txt.
	if err := verifyExcludedTestSupportInAreaDAG(filepath.Join("..", "areadag", "dag.txt")); err != nil {
		t.Fatalf("real hack/areadag/dag.txt should satisfy tripwire, got: %v", err)
	}

	// Pass case: synthetic dag.txt with testsupport declaration.
	good := filepath.Join(t.TempDir(), "dag.txt")
	if err := os.WriteFile(good, []byte("# comment\ntestsupport internal/hubstorefakes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := verifyExcludedTestSupportInAreaDAG(good); err != nil {
		t.Fatalf("synthetic testsupport dag.txt should pass, got: %v", err)
	}

	// Fail cases: promoted to area/leaf, commented out, missing, or unreadable.
	failCases := []struct {
		name    string
		content string
	}{
		{"promoted_to_area", "area internal/hubstorefakes\n"},
		{"promoted_to_leaf", "leaf internal/hubstorefakes\n"},
		{"commented_out", "# testsupport internal/hubstorefakes\n"},
		{"sibling_only", "testsupport internal/hubstorefakesx\n"},
		{"empty", "\n"},
	}
	for _, tc := range failCases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "dag.txt")
			if err := os.WriteFile(p, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := verifyExcludedTestSupportInAreaDAG(p); err == nil {
				t.Fatalf("expected tripwire failure for %s, got nil", tc.name)
			}
		})
	}
	if err := verifyExcludedTestSupportInAreaDAG(filepath.Join(t.TempDir(), "missing.txt")); err == nil {
		t.Fatal("expected tripwire failure for missing dag.txt, got nil")
	}
}

func TestSelectTargets_ExcludesOnlyExactHubStoreFakes(t *testing.T) {
	storePkg := &packages.Package{PkgPath: storePkgPath}
	withStore := func(path string) *packages.Package {
		return &packages.Package{
			PkgPath: path,
			Imports: map[string]*packages.Package{storePkgPath: storePkg},
		}
	}

	list := []*packages.Package{
		withStore(hubPkgPath),
		withStore("github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"),
		withStore("github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakesx"),
		withStore("github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes/sub"),
		withStore("github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"),
		withStore("github.com/GoogleCloudPlatform/scion/pkg/hub/internal/other"),
		{PkgPath: "github.com/GoogleCloudPlatform/scion/pkg/hub/nostore"},
	}

	got := selectTargets(list)
	want := []string{
		hubPkgPath,
		"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes/sub",
		"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakesx",
		"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil",
		"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/other",
	}
	assert.Equal(t, want, got)
}

func TestRun_DefaultScanEnforcesAreaDAGTripwire(t *testing.T) {
	tmp := t.TempDir()
	dagDir := filepath.Join(tmp, "hack", "areadag")
	require.NoError(t, os.MkdirAll(dagDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dagDir, "dag.txt"), []byte("area internal/hubstorefakes\n"), 0o600))

	var stdout, stderr bytes.Buffer
	got := run(tmp, nil, &stdout, &stderr)
	assert.Equal(t, 1, got, "default scan must fail with exit 1 when internal/hubstorefakes is not declared testsupport; stderr=%s", stderr.String())
	assert.Contains(t, stderr.String(), "not declared as 'testsupport internal/hubstorefakes'")
}
