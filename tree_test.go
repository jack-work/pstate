package pstate

import (
	"fmt"
	"reflect"
	"sort"
	"testing"
)

func TestValueCanonicalAndImmutable(t *testing.T) {
	value, err := ParseValue([]byte(` { "z": 1.0, "a": [true, null] } `))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := value.String(), `{"a":[true,null],"z":1.0}`; got != want {
		t.Fatalf("String()=%s want %s", got, want)
	}
	raw := value.Raw()
	raw[0] = 'x'
	if value.String()[0] == 'x' {
		t.Fatal("Raw exposed mutable storage")
	}
	if _, err := ParseValue([]byte(`1 2`)); err == nil {
		t.Fatal("accepted multiple values")
	}
}

func TestTreeOperationsSharingAndAVL(t *testing.T) {
	var sharing Tree
	for _, key := range []string{"d", "b", "f", "a", "c", "e", "g"} {
		sharing = sharing.Set(key, MustValue(`1`))
	}
	updated := sharing.Set("c", MustValue(`2`))
	if sharing.root == updated.root || sharing.root.right != updated.root.right {
		t.Fatal("expected changed path and shared unaffected subtree")
	}
	if got, _ := sharing.Get("c"); got.String() != "1" {
		t.Fatal("original tree mutated")
	}

	var tree Tree
	for i := 0; i < 1000; i++ {
		tree = tree.Set(fmt.Sprintf("%04d", i), MustValue(fmt.Sprint(i)))
	}
	assertValidTree(t, tree)
	for i := 0; i < 1000; i += 2 {
		tree = tree.Delete(fmt.Sprintf("%04d", i))
	}
	assertValidTree(t, tree)
	if tree.Len() != 500 {
		t.Fatalf("Len=%d", tree.Len())
	}
	var keys []string
	tree.Range(func(key string, _ Value) bool { keys = append(keys, key); return true })
	if !sort.StringsAreSorted(keys) {
		t.Fatal("Range is not sorted")
	}
}

func TestPatchImmutableOrdered(t *testing.T) {
	base := Tree{}.Set("keep", MustValue(`1`)).Set("remove", MustValue(`true`))
	p1 := Patch{}.Set("keep", MustValue(`2`))
	p2 := p1.Delete("remove").Set("twice", MustValue(`1`)).Set("twice", MustValue(`2`))
	if p1.Len() != 1 || p2.Len() != 4 {
		t.Fatalf("lengths %d %d", p1.Len(), p2.Len())
	}
	if _, ok := base.Apply(p1).Get("remove"); !ok {
		t.Fatal("extending patch mutated original")
	}
	result := base.Apply(p2)
	if _, ok := result.Get("remove"); ok {
		t.Fatal("delete failed")
	}
	if got, _ := result.Get("twice"); got.String() != "2" {
		t.Fatalf("last edit did not win: %s", got.String())
	}
}

func assertValidTree(t *testing.T, tree Tree) {
	t.Helper()
	var keys []string
	tree.Range(func(key string, _ Value) bool { keys = append(keys, key); return true })
	if !sort.StringsAreSorted(keys) {
		t.Fatalf("unsorted: %v", keys)
	}
	var walk func(*node) (int, int)
	walk = func(n *node) (int, int) {
		if n == nil {
			return 0, 0
		}
		lh, ls := walk(n.left)
		rh, rs := walk(n.right)
		if d := lh - rh; d < -1 || d > 1 {
			t.Errorf("%q balance %d", n.key, d)
		}
		if n.height != 1+max(lh, rh) || n.size != 1+ls+rs {
			t.Errorf("bad metadata at %q", n.key)
		}
		return n.height, n.size
	}
	_, size := walk(tree.root)
	if !reflect.DeepEqual(size, tree.Len()) {
		t.Fatalf("size=%d Len=%d", size, tree.Len())
	}
}
