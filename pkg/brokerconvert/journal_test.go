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

//go:build !windows

package brokerconvert

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var testNow = time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)

func newTestJournal(t *testing.T) *Journal {
	t.Helper()
	j, err := NewJournal("digest", "legacy-id", testNow)
	require.NoError(t, err)
	return j
}

func TestJournal_SaveLoadRoundTrip(t *testing.T) {
	g := t.TempDir()
	got, err := LoadJournal(g)
	require.NoError(t, err)
	assert.Nil(t, got, "no journal yet")

	j := newTestJournal(t)
	j.Register = append(j.Register, RegisterItem{Key: "k8s", Name: "k8s", ItemStatus: ItemStatus{State: StepStarted}})
	require.NoError(t, SaveJournal(g, j, testNow))

	got, err = LoadJournal(g)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, j.RunID, got.RunID)
	assert.Equal(t, "digest", got.PlanDigest)
	assert.True(t, got.HasStarted())
	assert.Len(t, got.RunID, 32)
}

func TestJournal_OwnerOnlyModes(t *testing.T) {
	g := t.TempDir()
	require.NoError(t, SaveJournal(g, newTestJournal(t), testNow))
	name, err := WriteEvidenceCopy(g, "run1", []byte("a: 1\n"))
	require.NoError(t, err)

	for _, p := range []string{
		filepath.Join(ConvertDir(g), JournalFileName),
		filepath.Join(ConvertDir(g), name),
	} {
		fi, err := os.Lstat(p)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm(), p)
	}
	fi, err := os.Lstat(ConvertDir(g))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), fi.Mode().Perm())
	entries, err := os.ReadDir(ConvertDir(g))
	require.NoError(t, err)
	for _, e := range entries {
		assert.NotContains(t, e.Name(), ".tmp-", "no temporary file left behind")
	}
}

// Named mutant target: writing the journal through a link at its path.
func TestJournal_RefusesSymlinkAtJournalAndDir(t *testing.T) {
	t.Run("link at the journal path is replaced, not written through", func(t *testing.T) {
		g := t.TempDir()
		require.NoError(t, os.MkdirAll(ConvertDir(g), 0o700))
		victim := filepath.Join(t.TempDir(), "victim")
		require.NoError(t, os.WriteFile(victim, []byte("untouched"), 0o600))
		require.NoError(t, os.Symlink(victim, filepath.Join(ConvertDir(g), JournalFileName)))

		require.NoError(t, SaveJournal(g, newTestJournal(t), testNow))

		data, err := os.ReadFile(victim)
		require.NoError(t, err)
		assert.Equal(t, "untouched", string(data), "the link target must not be written")
		fi, err := os.Lstat(filepath.Join(ConvertDir(g), JournalFileName))
		require.NoError(t, err)
		assert.True(t, fi.Mode().IsRegular(), "the link is replaced by the journal")
	})
	t.Run("link at the convert directory is refused", func(t *testing.T) {
		g := t.TempDir()
		elsewhere := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(g, "runtime-brokers"), 0o700))
		require.NoError(t, os.Symlink(elsewhere, ConvertDir(g)))

		require.Error(t, SaveJournal(g, newTestJournal(t), testNow))
		_, err := os.Lstat(filepath.Join(elsewhere, JournalFileName))
		assert.True(t, errors.Is(err, os.ErrNotExist), "nothing is written through the link")
	})
	t.Run("link at runtime-brokers is refused", func(t *testing.T) {
		g := t.TempDir()
		elsewhere := t.TempDir()
		require.NoError(t, os.Symlink(elsewhere, filepath.Join(g, "runtime-brokers")))
		require.Error(t, SaveJournal(g, newTestJournal(t), testNow))
	})
	t.Run("load refuses a link at the journal path", func(t *testing.T) {
		g := t.TempDir()
		require.NoError(t, os.MkdirAll(ConvertDir(g), 0o700))
		other := filepath.Join(t.TempDir(), "j.json")
		require.NoError(t, os.WriteFile(other, []byte(`{"schemaVersion":1}`), 0o600))
		require.NoError(t, os.Symlink(other, filepath.Join(ConvertDir(g), JournalFileName)))
		_, err := LoadJournal(g)
		assert.ErrorIs(t, err, ErrJournalUnreadable)
	})
}

func TestJournal_LoadRefusesNonPrivateAndInvalid(t *testing.T) {
	g := t.TempDir()
	require.NoError(t, os.MkdirAll(ConvertDir(g), 0o700))
	p := filepath.Join(ConvertDir(g), JournalFileName)

	require.NoError(t, os.WriteFile(p, []byte(`{"schemaVersion":1}`), 0o644))
	require.NoError(t, os.Chmod(p, 0o644))
	_, err := LoadJournal(g)
	assert.ErrorIs(t, err, ErrJournalUnreadable, "a group- or world-readable journal is refused")

	require.NoError(t, os.Chmod(p, 0o600))
	require.NoError(t, os.WriteFile(p, []byte(`not json`), 0o600))
	_, err = LoadJournal(g)
	assert.ErrorIs(t, err, ErrJournalUnreadable)

	require.NoError(t, os.WriteFile(p, []byte(`{"schemaVersion":2}`), 0o600))
	_, err = LoadJournal(g)
	assert.ErrorIs(t, err, ErrJournalUnreadable)
}

func TestWriteEvidenceCopy_KeepsFirstCopy(t *testing.T) {
	g := t.TempDir()
	name, err := WriteEvidenceCopy(g, "run1", []byte("first\n"))
	require.NoError(t, err)
	assert.Equal(t, "settings-before-run1.yaml", name)
	_, err = WriteEvidenceCopy(g, "run1", []byte("second\n"))
	require.NoError(t, err)
	data, err := ReadRunCopy(g, name)
	require.NoError(t, err)
	assert.Equal(t, "first\n", string(data))

	iname, err := WriteInstancesCopy(g, "run1", []byte("- key: a\n"))
	require.NoError(t, err)
	assert.Equal(t, "instances-written-run1.yaml", iname)
	_, err = ReadRunCopy(g, "../journal.json")
	assert.Error(t, err)
}

func TestJournal_HasStarted(t *testing.T) {
	var nilJ *Journal
	assert.False(t, nilJ.HasStarted())
	j := newTestJournal(t)
	assert.False(t, j.HasStarted())
	j.Projects = []ProjectItem{{ProjectID: "p", ItemStatus: ItemStatus{State: StepDone}}}
	assert.False(t, j.HasStarted())
	j.Rollback = &RollbackRecord{Moved: []MovedItem{{Key: "k", ItemStatus: ItemStatus{State: StepStarted}}}}
	assert.True(t, j.HasStarted())
}

func TestJournal_HasStarted_RolledBack(t *testing.T) {
	// Once a rollback completes, historical forward-apply items left "started"
	// by the failed apply remain for audit but no longer represent an active
	// interrupted operation.
	cases := []struct {
		name  string
		setup func(j *Journal)
	}{
		{"register", func(j *Journal) {
			j.Register = []RegisterItem{{Key: "k8s", ItemStatus: ItemStatus{State: StepStarted, Error: "register failed"}}}
		}},
		{"capacity", func(j *Journal) {
			j.Register = []RegisterItem{{Key: "k8s", ItemStatus: ItemStatus{State: StepDone}, Capacity: ItemStatus{State: StepStarted}}}
		}},
		{"settings", func(j *Journal) { j.Settings.State = StepStarted }},
		{"projects", func(j *Journal) {
			j.Projects = []ProjectItem{{ProjectID: "p-1", ItemStatus: ItemStatus{State: StepStarted}}}
		}},
		{"switch", func(j *Journal) { j.Switch.State = StepStarted }},
		{"adopted", func(j *Journal) {
			j.AdoptedAgents = []AdoptedAgentItem{{AgentID: "a-1", HubRepinned: ItemStatus{State: StepStarted}}}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, activeState := range []JournalState{JournalApplying, JournalAwaitingStop, JournalRollingBack} {
				j := newTestJournal(t)
				j.State = activeState
				tc.setup(j)
				assert.True(t, j.HasStarted(), "state %s must still report started", activeState)
			}

			j := newTestJournal(t)
			j.State = JournalRolledBack
			tc.setup(j)
			j.Rollback = &RollbackRecord{
				Settings: ItemStatus{State: StepDone},
				Moved:    []MovedItem{{Key: "k8s", ItemStatus: ItemStatus{State: StepDone}}},
			}
			assert.False(t, j.HasStarted(), "completed rollback must not report forward-apply started item")
		})
	}

	t.Run("rollback item still started fails closed even when state is rolled-back", func(t *testing.T) {
		j := newTestJournal(t)
		j.State = JournalRolledBack
		j.Rollback = &RollbackRecord{
			Settings:   ItemStatus{State: StepDone},
			Deregister: []DeregisterItem{{BrokerID: "b-1", ItemStatus: ItemStatus{State: StepStarted}}},
		}
		assert.True(t, j.HasStarted())
	})

	t.Run("rolled-back with missing or incomplete rollback record fails closed", func(t *testing.T) {
		incomplete := []struct {
			name  string
			setup func(j *Journal)
		}{
			{"nil rollback record", func(j *Journal) {
				j.Rollback = nil
			}},
			{"pending settings", func(j *Journal) {
				j.Rollback = &RollbackRecord{Settings: ItemStatus{State: StepPending}}
			}},
			{"empty settings state", func(j *Journal) {
				j.Rollback = &RollbackRecord{}
			}},
			{"pending deregister", func(j *Journal) {
				j.Rollback = &RollbackRecord{
					Settings:   ItemStatus{State: StepDone},
					Deregister: []DeregisterItem{{BrokerID: "b-1", ItemStatus: ItemStatus{State: StepPending}}},
				}
			}},
			{"pending project", func(j *Journal) {
				j.Rollback = &RollbackRecord{
					Settings: ItemStatus{State: StepDone},
					Projects: []RollbackProjectItem{{ProjectID: "p-1", ItemStatus: ItemStatus{State: StepPending}}},
				}
			}},
			{"pending moved", func(j *Journal) {
				j.Rollback = &RollbackRecord{
					Settings: ItemStatus{State: StepDone},
					Moved:    []MovedItem{{Key: "k8s", ItemStatus: ItemStatus{State: StepPending}}},
				}
			}},
			{"pending adopted hub revert", func(j *Journal) {
				j.Rollback = &RollbackRecord{
					Settings: ItemStatus{State: StepDone},
					Adopted: []RollbackAdoptedItem{{
						AgentID:          "a-1",
						HubReverted:      ItemStatus{State: StepPending},
						OwnershipRemoved: ItemStatus{State: StepDone},
					}},
				}
			}},
			{"pending adopted ownership removal", func(j *Journal) {
				j.Rollback = &RollbackRecord{
					Settings: ItemStatus{State: StepDone},
					Adopted: []RollbackAdoptedItem{{
						AgentID:          "a-1",
						HubReverted:      ItemStatus{State: StepDone},
						OwnershipRemoved: ItemStatus{State: StepPending},
					}},
				}
			}},
			{"started credentials cleanup", func(j *Journal) {
				j.Register = []RegisterItem{{
					Key:                "k8s",
					ItemStatus:         ItemStatus{State: StepDone},
					CredentialsCleanup: &ItemStatus{State: StepStarted, Error: "cleanup failed"},
				}}
				j.Rollback = &RollbackRecord{Settings: ItemStatus{State: StepDone}}
			}},
		}
		for _, tc := range incomplete {
			t.Run(tc.name, func(t *testing.T) {
				j := newTestJournal(t)
				j.State = JournalRolledBack
				tc.setup(j)
				assert.True(t, j.HasStarted())
			})
		}
	})

	t.Run("rolled-back with pending credentials cleanup on un-registered instance passes", func(t *testing.T) {
		j := newTestJournal(t)
		j.State = JournalRolledBack
		j.Register = []RegisterItem{
			{Key: "k8s", ItemStatus: ItemStatus{State: StepStarted, Error: "register failed"}, CredentialsCleanup: &ItemStatus{State: StepDone}},
			{Key: "docker", ItemStatus: ItemStatus{State: StepPending}, CredentialsCleanup: &ItemStatus{State: StepPending}},
		}
		j.Rollback = &RollbackRecord{
			Settings: ItemStatus{State: StepDone},
			Moved:    []MovedItem{{Key: "k8s", ItemStatus: ItemStatus{State: StepDone}}},
		}
		assert.False(t, j.HasStarted())
	})
}

func TestJournal_HasStarted_StateMatrix(t *testing.T) {
	doneForward := func(j *Journal) {
		j.Settings.State = StepDone
		j.Switch.State = StepDone
		j.Register = []RegisterItem{{Key: "k8s", ItemStatus: ItemStatus{State: StepDone}, Capacity: ItemStatus{State: StepDone}}}
		j.Projects = []ProjectItem{{ProjectID: "p-1", ItemStatus: ItemStatus{State: StepDone}}}
	}

	cases := []struct {
		name  string
		setup func(j *Journal)
		want  bool
	}{
		{
			name:  "applying with all items pending or done allows",
			setup: func(j *Journal) { j.State = JournalApplying; j.Settings.State = StepDone },
			want:  false,
		},
		{
			name:  "applying with started forward item blocks",
			setup: func(j *Journal) { j.State = JournalApplying; j.Settings.State = StepStarted },
			want:  true,
		},
		{
			name: "awaiting-stop apply without rollback record allows",
			setup: func(j *Journal) {
				j.State = JournalAwaitingStop
				j.Register = []RegisterItem{{Key: "k8s", ItemStatus: ItemStatus{State: StepDone}}}
			},
			want: false,
		},
		{
			name: "awaiting-stop apply with started forward item blocks",
			setup: func(j *Journal) {
				j.State = JournalAwaitingStop
				j.Register = []RegisterItem{{Key: "k8s", ItemStatus: ItemStatus{State: StepStarted}}}
			},
			want: true,
		},
		{
			name: "awaiting-stop rollback with done forward items and pending local rollback blocks",
			setup: func(j *Journal) {
				j.State = JournalAwaitingStop
				doneForward(j)
				j.Rollback = &RollbackRecord{
					Settings:   ItemStatus{State: StepPending},
					Deregister: []DeregisterItem{{BrokerID: "b-1", ItemStatus: ItemStatus{State: StepDone}}},
					Moved:      []MovedItem{{Key: "k8s", ItemStatus: ItemStatus{State: StepPending}}},
				}
			},
			want: true,
		},
		{
			name:  "applied with all items done allows",
			setup: func(j *Journal) { j.State = JournalApplied; doneForward(j) },
			want:  false,
		},
		{
			name: "applied with started forward item blocks",
			setup: func(j *Journal) {
				j.State = JournalApplied
				doneForward(j)
				j.Projects[0].State = StepStarted
			},
			want: true,
		},
		{
			name: "applied with started credentials cleanup blocks",
			setup: func(j *Journal) {
				j.State = JournalApplied
				doneForward(j)
				j.Register[0].CredentialsCleanup = &ItemStatus{State: StepStarted}
			},
			want: true,
		},
		{
			name: "rolling-back with done forward items and pending rollback items blocks",
			setup: func(j *Journal) {
				j.State = JournalRollingBack
				doneForward(j)
				j.Rollback = &RollbackRecord{
					Settings:   ItemStatus{State: StepPending},
					Deregister: []DeregisterItem{{BrokerID: "b-1", ItemStatus: ItemStatus{State: StepDone}}},
					Moved:      []MovedItem{{Key: "k8s", ItemStatus: ItemStatus{State: StepPending}}},
				}
			},
			want: true,
		},
		{
			name: "rolled-back with complete rollback record and historical started apply item allows",
			setup: func(j *Journal) {
				j.State = JournalRolledBack
				j.Register = []RegisterItem{{Key: "k8s", ItemStatus: ItemStatus{State: StepStarted, Error: "register failed"}}}
				j.Rollback = &RollbackRecord{
					Settings: ItemStatus{State: StepDone},
					Moved:    []MovedItem{{Key: "k8s", ItemStatus: ItemStatus{State: StepDone}}},
				}
			},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			j := newTestJournal(t)
			tc.setup(j)
			assert.Equal(t, tc.want, j.HasStarted())
		})
	}
}
