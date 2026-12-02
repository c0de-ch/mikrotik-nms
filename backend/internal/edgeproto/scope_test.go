package edgeproto

import "testing"

// Every stored kind says what fences it: a new kind without a scope would be
// stored from anyone.
func TestEveryKindHasAScope(t *testing.T) {
	for _, k := range Kinds() {
		if ScopeOf(k) == 0 {
			t.Errorf("kind %s has no fence scope: add it to scopes", k)
		}
	}
	for _, k := range LiveKinds() {
		if ScopeOf(k) != 0 {
			t.Errorf("live kind %s has a scope: it is never stored", k)
		}
	}
	if len(scopes) != len(Kinds()) {
		t.Errorf("scopes lists %d kinds, Kinds() %d: a kind listed twice or one that is gone", len(scopes), len(Kinds()))
	}
}
