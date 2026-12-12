package objstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
)

// Mem is an in-memory Store for tests.
type Mem struct {
	mu   sync.Mutex
	objs map[string][]byte
	// FailPut, when set, is returned by Put (F21: the object store is down).
	FailPut error
}

// NewMem returns an empty Mem.
func NewMem() *Mem { return &Mem{objs: map[string][]byte{}} }

// Put implements Store.
func (m *Mem) Put(_ context.Context, key string, r io.Reader) ([32]byte, int64, error) {
	b, err := io.ReadAll(r)
	if err != nil {
		return [32]byte{}, 0, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.FailPut != nil {
		return [32]byte{}, 0, m.FailPut
	}
	m.objs[key] = b
	return sha256.Sum256(b), int64(len(b)), nil
}

// Get implements Store.
func (m *Mem) Get(_ context.Context, key string) (io.ReadCloser, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.objs[key]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, key)
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

// List implements Store.
func (m *Mem) List(_ context.Context, prefix string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var keys []string
	for k := range m.objs {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	return keys, nil
}

// Delete implements Store.
func (m *Mem) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objs, key)
	return nil
}
