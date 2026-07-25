// Package pstate provides a schema-free persistent JSON state store for jobs
// and services. It combines immutable ordered snapshots, lock-free in-process
// models, and process-safe atomic file transactions.
package pstate

// Tree is an immutable, string-keyed ordered map of JSON values. Its zero value
// is empty. Set and Delete share all unaffected nodes with the original tree.
type Tree struct {
	root *node
}

type node struct {
	key         string
	value       Value
	left, right *node
	height      int
	size        int
}

// Len returns the number of entries.
func (t Tree) Len() int { return nodeSize(t.root) }

// Get looks up key.
func (t Tree) Get(key string) (Value, bool) {
	for n := t.root; n != nil; {
		switch {
		case key < n.key:
			n = n.left
		case key > n.key:
			n = n.right
		default:
			return n.value, true
		}
	}
	return Value{}, false
}

// Set returns a tree containing key and value. The receiver is unchanged.
func (t Tree) Set(key string, value Value) Tree {
	return Tree{root: setNode(t.root, key, value)}
}

// Delete returns a tree without key. An absent key returns the original tree.
func (t Tree) Delete(key string) Tree {
	root, _ := deleteNode(t.root, key)
	return Tree{root: root}
}

// Range visits entries in lexical key order and stops when yield returns false.
func (t Tree) Range(yield func(key string, value Value) bool) {
	rangeNode(t.root, yield)
}

// Apply applies an ordered patch and returns the resulting immutable tree.
func (t Tree) Apply(p Patch) Tree {
	for _, e := range p.edits {
		if e.delete {
			t = t.Delete(e.key)
		} else {
			t = t.Set(e.key, e.value)
		}
	}
	return t
}

func setNode(n *node, key string, value Value) *node {
	if n == nil {
		return makeNode(key, value, nil, nil)
	}
	if key < n.key {
		return balance(makeNode(n.key, n.value, setNode(n.left, key, value), n.right))
	}
	if key > n.key {
		return balance(makeNode(n.key, n.value, n.left, setNode(n.right, key, value)))
	}
	return makeNode(key, value, n.left, n.right)
}

func deleteNode(n *node, key string) (*node, bool) {
	if n == nil {
		return nil, false
	}
	if key < n.key {
		left, found := deleteNode(n.left, key)
		if !found {
			return n, false
		}
		return balance(makeNode(n.key, n.value, left, n.right)), true
	}
	if key > n.key {
		right, found := deleteNode(n.right, key)
		if !found {
			return n, false
		}
		return balance(makeNode(n.key, n.value, n.left, right)), true
	}
	if n.left == nil {
		return n.right, true
	}
	if n.right == nil {
		return n.left, true
	}
	successor := minNode(n.right)
	return balance(makeNode(successor.key, successor.value, n.left, deleteMin(n.right))), true
}

func deleteMin(n *node) *node {
	if n.left == nil {
		return n.right
	}
	return balance(makeNode(n.key, n.value, deleteMin(n.left), n.right))
}

func minNode(n *node) *node {
	for n.left != nil {
		n = n.left
	}
	return n
}

func rangeNode(n *node, yield func(string, Value) bool) bool {
	if n == nil {
		return true
	}
	return rangeNode(n.left, yield) && yield(n.key, n.value) && rangeNode(n.right, yield)
}

func makeNode(key string, value Value, left, right *node) *node {
	return &node{key: key, value: value, left: left, right: right,
		height: 1 + max(nodeHeight(left), nodeHeight(right)),
		size:   1 + nodeSize(left) + nodeSize(right)}
}

func balance(n *node) *node {
	factor := nodeHeight(n.left) - nodeHeight(n.right)
	if factor > 1 {
		if nodeHeight(n.left.left) < nodeHeight(n.left.right) {
			n = makeNode(n.key, n.value, rotateLeft(n.left), n.right)
		}
		return rotateRight(n)
	}
	if factor < -1 {
		if nodeHeight(n.right.right) < nodeHeight(n.right.left) {
			n = makeNode(n.key, n.value, n.left, rotateRight(n.right))
		}
		return rotateLeft(n)
	}
	return n
}

func rotateLeft(n *node) *node {
	r := n.right
	return makeNode(r.key, r.value, makeNode(n.key, n.value, n.left, r.left), r.right)
}

func rotateRight(n *node) *node {
	l := n.left
	return makeNode(l.key, l.value, l.left, makeNode(n.key, n.value, l.right, n.right))
}

func nodeHeight(n *node) int {
	if n == nil {
		return 0
	}
	return n.height
}
func nodeSize(n *node) int {
	if n == nil {
		return 0
	}
	return n.size
}
func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}
