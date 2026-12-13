package pyunwind

import "testing"

func resetResolvers(t *testing.T) {
	t.Helper()
	resolversMu.Lock()
	clear(resolvers)
	resolversMu.Unlock()
	t.Cleanup(func() {
		resolversMu.Lock()
		clear(resolvers)
		resolversMu.Unlock()
	})
}

func resolverCount() int {
	resolversMu.RLock()
	defer resolversMu.RUnlock()
	n := 0
	for _, rs := range resolvers {
		n += len(rs)
	}
	return n
}

func TestModuleCloseRemovesOnlyItsResolvers(t *testing.T) {
	resetResolvers(t)
	a, b := Module().(*module), Module().(*module)
	if a.owner == b.owner || a.owner == 0 {
		t.Fatalf("module owners must be distinct and non-zero: %d %d", a.owner, b.owner)
	}
	ra, rb := &Resolver{}, &Resolver{}
	installResolverFor(a.owner, 7, ra)
	installResolverFor(b.owner, 7, rb)
	if resolverFor(7) != rb {
		t.Fatal("the most recent installer answers")
	}
	_ = a.Close()
	if resolverFor(7) != rb {
		t.Fatal("closing A removed B's resolver")
	}
	_ = b.Close()
	if resolverFor(7) != nil {
		t.Fatal("closing B left a resolver behind")
	}
}

func TestRemoveForOneOwnerKeepsTheOther(t *testing.T) {
	resetResolvers(t)
	a, b := Module().(*module), Module().(*module)
	ra, rb := &Resolver{}, &Resolver{}
	installResolverFor(b.owner, 7, rb)
	installResolverFor(a.owner, 7, ra)
	removeResolverFor(a.owner, 7)
	if resolverFor(7) != rb {
		t.Fatal("removing A's entry must leave B's")
	}
	installResolverFor(b.owner, 7, ra) // replacing B's entry keeps one per owner
	if resolverCount() != 1 || resolverFor(7) != ra {
		t.Fatalf("replace: %d entries, want 1", resolverCount())
	}
}

func TestRepeatedCaptureLeavesNoResolvers(t *testing.T) {
	resetResolvers(t)
	for range 3 {
		m := Module().(*module)
		installResolverFor(m.owner, 7, &Resolver{})
		installResolverFor(m.owner, 8, &Resolver{})
		_ = m.Close()
	}
	if n := resolverCount(); n != 0 {
		t.Fatalf("%d resolvers outlived their captures", n)
	}
}

func TestExportedShimIsOwnerZero(t *testing.T) {
	resetResolvers(t)
	m := Module().(*module)
	r0, rm := &Resolver{}, &Resolver{}
	InstallResolver(7, r0)
	installResolverFor(m.owner, 7, rm)
	RemoveResolver(7) // owner 0 only
	if resolverFor(7) != rm {
		t.Fatal("RemoveResolver touched a module's entry")
	}
	_ = m.Close()
	if resolverFor(7) != nil {
		t.Fatal("entries left")
	}
}
