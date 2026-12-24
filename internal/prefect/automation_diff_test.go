package prefect

import "testing"

// remoteFromSpec simulates the API's view of a just-synced automation: same
// content as the spec, decoded from JSON (float64 numbers, []any slices), with
// server-assigned trigger ids and defaults layered on top.
func remoteFromSpec(t *testing.T, spec *AutomationSpec) *Automation {
	t.Helper()
	trigger, ok := normalizeJSON(spec.Trigger).(map[string]any)
	if !ok {
		t.Fatal("trigger did not normalize to a map")
	}
	trigger["id"] = "11111111-1111-1111-1111-111111111111"
	remote := &Automation{
		Name:        spec.Name,
		Description: spec.Description,
		Trigger:     trigger,
		Actions:     []map[string]any{},
	}
	if spec.Enabled != nil {
		remote.Enabled = *spec.Enabled
	}
	for _, a := range spec.Actions {
		remote.Actions = append(remote.Actions, normalizeJSON(a).(map[string]any))
	}
	return remote
}

func zombieSpec() *AutomationSpec {
	enabled := true
	return &AutomationSpec{
		Name:        "zombie-flow-detection",
		Description: "Marks flow runs as Crashed when heartbeats stop arriving.",
		Enabled:     &enabled,
		Trigger: map[string]any{
			keyType:         "event",
			"posture":       "Proactive",
			"match":         map[string]any{"prefect.resource.id": "prefect.flow-run.*"},
			"match_related": map[string]any{},
			"after":         []string{"prefect.flow-run.heartbeat"},
			"expect":        []string{"prefect.flow-run.*"},
			"for_each":      []string{"prefect.resource.id"},
			"threshold":     1,
			"within":        540,
		},
		Actions: []map[string]any{{
			keyType:   "change-flow-run-state",
			"state":   "CRASHED",
			"message": "no heartbeat",
		}},
	}
}

func TestAutomationUpToDate(t *testing.T) {
	t.Run("matches despite remote trigger id, JSON number types and server-filled action defaults", func(t *testing.T) {
		spec := zombieSpec()
		remote := remoteFromSpec(t, spec)
		// The server echoes change-flow-run-state actions with fields the spec
		// never sends (verified live on Prefect 3.6.28).
		remote.Actions[0]["name"] = nil
		remote.Actions[0]["force"] = false
		if !AutomationUpToDate(remote, spec) {
			t.Fatal("up to date = false for an identical automation; want true")
		}
	})

	t.Run("detects a trigger field change", func(t *testing.T) {
		spec := zombieSpec()
		remote := remoteFromSpec(t, spec)
		remote.Trigger["within"] = float64(300)
		if AutomationUpToDate(remote, spec) {
			t.Fatal("up to date = true with a different trigger.within; want false")
		}
	})

	t.Run("detects an action change", func(t *testing.T) {
		spec := zombieSpec()
		remote := remoteFromSpec(t, spec)
		remote.Actions[0]["state"] = "CANCELLED"
		if AutomationUpToDate(remote, spec) {
			t.Fatal("up to date = true with a different action state; want false")
		}
	})

	t.Run("detects name, description and enabled changes", func(t *testing.T) {
		spec := zombieSpec()

		remote := remoteFromSpec(t, spec)
		remote.Name = "renamed"
		if AutomationUpToDate(remote, spec) {
			t.Fatal("up to date = true with a different name; want false")
		}

		remote = remoteFromSpec(t, spec)
		remote.Description = "changed"
		if AutomationUpToDate(remote, spec) {
			t.Fatal("up to date = true with a different description; want false")
		}

		remote = remoteFromSpec(t, spec)
		remote.Enabled = false
		if AutomationUpToDate(remote, spec) {
			t.Fatal("up to date = true with a different enabled; want false")
		}
	})

	t.Run("detects an action count change", func(t *testing.T) {
		spec := zombieSpec()
		remote := remoteFromSpec(t, spec)
		remote.Actions = append(remote.Actions, map[string]any{keyType: "do-nothing"})
		if AutomationUpToDate(remote, spec) {
			t.Fatal("up to date = true with an extra remote action; want false")
		}
	})

	t.Run("matches when the server reorders set-typed trigger fields", func(t *testing.T) {
		for _, field := range []string{keyAfter, keyExpect, keyForEach} {
			t.Run(field, func(t *testing.T) {
				spec := zombieSpec()
				spec.Trigger[field] = []string{"first", "second", "third"}
				remote := remoteFromSpec(t, spec)
				remote.Trigger[field] = []any{"third", "first", "second"}
				if !AutomationUpToDate(remote, spec) {
					t.Fatalf("up to date = false for reordered %s; want true", field)
				}
			})
		}
	})

	t.Run("matches when the server reorders a child event trigger set", func(t *testing.T) {
		spec := zombieSpec()
		spec.Trigger = map[string]any{
			keyType:   "compound",
			"require": "all",
			keyTriggers: []map[string]any{{
				keyType:   "event",
				keyExpect: []string{"first", "second"},
			}},
		}
		remote := remoteFromSpec(t, spec)
		children := remote.Trigger[keyTriggers].([]any)
		child := children[0].(map[string]any)
		child[keyExpect] = []any{"second", "first"}
		if !AutomationUpToDate(remote, spec) {
			t.Fatal("up to date = false for a reordered child event trigger set; want true")
		}
	})

	t.Run("detects a set-typed trigger field content change", func(t *testing.T) {
		spec := zombieSpec()
		spec.Trigger["expect"] = []string{"prefect.flow-run.Pending", "prefect.flow-run.Running"}
		remote := remoteFromSpec(t, spec)
		remote.Trigger["expect"] = []any{"prefect.flow-run.Pending", "prefect.flow-run.Crashed"}
		if AutomationUpToDate(remote, spec) {
			t.Fatal("up to date = true with different expect content; want false")
		}
	})

	t.Run("detects reordered slices in action parameters", func(t *testing.T) {
		spec := zombieSpec()
		spec.Actions[0]["parameters"] = map[string]any{
			keyExpect: []string{"first", "second"},
		}
		remote := remoteFromSpec(t, spec)
		parameters := remote.Actions[0]["parameters"].(map[string]any)
		parameters[keyExpect] = []any{"second", "first"}
		if AutomationUpToDate(remote, spec) {
			t.Fatal("up to date = true for reordered action parameters; want false")
		}
	})

	t.Run("detects a key removed from a free-form object", func(t *testing.T) {
		spec := zombieSpec()
		spec.Actions = []map[string]any{{
			keyType:         actionTypeRunDeployment,
			keyParameters:   map[string]any{"kept": "a"},
			keyJobVariables: map[string]any{"cpu": "1"},
		}}
		tests := map[string]func(*Automation) map[string]any{
			keyParameters:   func(a *Automation) map[string]any { return a.Actions[0] },
			keyJobVariables: func(a *Automation) map[string]any { return a.Actions[0] },
			keyMatch:        func(a *Automation) map[string]any { return a.Trigger },
			keyMatchRelated: func(a *Automation) map[string]any { return a.Trigger },
		}
		for key, parent := range tests {
			t.Run(key, func(t *testing.T) {
				remote := remoteFromSpec(t, spec)
				parent(remote)[key].(map[string]any)["removed"] = "b"
				if AutomationUpToDate(remote, spec) {
					t.Fatalf("up to date = true with an extra key in the remote %s; want false", key)
				}
			})
		}
	})

	t.Run("detects parameters removed from an action", func(t *testing.T) {
		spec := zombieSpec()
		remote := remoteFromSpec(t, spec)
		remote.Actions[0][keyParameters] = map[string]any{"removed": "b"}
		if AutomationUpToDate(remote, spec) {
			t.Fatal("up to date = true with parameters that the spec no longer has; want false")
		}
	})

	t.Run("matches when the server returns null or empty for unset parameters", func(t *testing.T) {
		for _, unset := range []any{nil, map[string]any{}} {
			spec := zombieSpec()
			remote := remoteFromSpec(t, spec)
			remote.Actions[0][keyParameters] = unset
			remote.Actions[0][keyJobVariables] = unset
			if !AutomationUpToDate(remote, spec) {
				t.Fatalf("up to date = false with unset parameters returned as %v; want true", unset)
			}
		}
	})

	t.Run("nil desired action lists match empty remote lists", func(t *testing.T) {
		spec := zombieSpec()
		remote := remoteFromSpec(t, spec)
		remote.ActionsOnTrigger = []map[string]any{}
		remote.ActionsOnResolve = nil
		if !AutomationUpToDate(remote, spec) {
			t.Fatal("up to date = false with nil-vs-empty action lists; want true")
		}
	})
}
