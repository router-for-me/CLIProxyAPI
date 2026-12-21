package helps

import "testing"

func TestBoundedLRUEvictionAndOperations(t *testing.T) {
	cache := NewBoundedLRU[string, int](2)
	cache.Set("a", 1)
	cache.Set("b", 2)
	if cache.Len() != 2 {
		t.Fatalf("Len() = %d, want 2", cache.Len())
	}

	// Touch "a" so "b" becomes LRU.
	if v, ok := cache.Get("a"); !ok || v != 1 {
		t.Fatalf("Get(a) = (%d, %v), want (1, true)", v, ok)
	}

	// Inserting "c" must evict "b" and retain "a" and "c".
	cache.Set("c", 3)
	if cache.Len() != 2 {
		t.Fatalf("Len() after eviction = %d, want 2", cache.Len())
	}
	if _, ok := cache.Get("b"); ok {
		t.Fatal("expected key b to be evicted")
	}
	if v, ok := cache.Get("a"); !ok || v != 1 {
		t.Fatalf("Get(a) = (%d, %v), want (1, true)", v, ok)
	}
	if v, ok := cache.Get("c"); !ok || v != 3 {
		t.Fatalf("Get(c) = (%d, %v), want (3, true)", v, ok)
	}

	cache.Delete("a")
	if cache.Len() != 1 {
		t.Fatalf("Len() after delete = %d, want 1", cache.Len())
	}
	cache.Purge()
	if cache.Len() != 0 {
		t.Fatalf("Len() after purge = %d, want 0", cache.Len())
	}
}
