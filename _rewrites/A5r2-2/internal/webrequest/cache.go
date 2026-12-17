package webrequest

import (
	"sync"

	"github.com/expr-lang/expr/vm"
	"github.com/golang/groupcache/lru"
)

// maxCompiledExpressionCacheEntries is the default capacity of the compile cache.
const maxCompiledExpressionCacheEntries = 4096

// expressionCacheKey identifies a compiled program; Prefix separates option sets (L1).
type expressionCacheKey struct {
	Prefix     string
	Expression string
}

// compileCache is a mutex-guarded github.com/golang/groupcache/lru cache of *vm.Program.
// Both get and put take the exclusive lock (lru.Get mutates recency state; see S1).
type compileCache struct {
	lru *lru.Cache
	mu  sync.Mutex
}

// newCompileCache returns an empty cache holding at most maxEntries programs
// (maxCompiledExpressionCacheEntries when maxEntries < 1).
func newCompileCache(maxEntries int) *compileCache {
	if maxEntries < 1 {
		maxEntries = maxCompiledExpressionCacheEntries
	}
	return &compileCache{lru: lru.New(maxEntries)}
}

// get returns the cached program for key, marking it most recently used.
func (c *compileCache) get(key expressionCacheKey) (*vm.Program, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.lru.Get(key)
	if !ok {
		return nil, false
	}
	program, ok := v.(*vm.Program)
	return program, ok
}

// put stores program under key, evicting the least recently used entry when full.
func (c *compileCache) put(key expressionCacheKey, program *vm.Program) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lru.Add(key, program)
}
