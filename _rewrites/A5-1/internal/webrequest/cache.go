package webrequest

import (
	"sync"

	"github.com/expr-lang/expr/vm"
	"github.com/golang/groupcache/lru"
)

// maxCompiledExpressionCacheEntries is the default capacity of the compiled-expression LRU cache.
const maxCompiledExpressionCacheEntries = 4096

// expressionCacheKey identifies a compiled program; Prefix separates option sets (for example trigger
// expressions are compiled with expr.AsBool()).
type expressionCacheKey struct {
	Prefix     string
	Expression string
}

// compileCache is a mutex-guarded LRU cache of compiled expr programs.
type compileCache struct {
	lru *lru.Cache
	mu  sync.RWMutex
}

// newCompileCache returns a cache holding at most maxEntries programs. maxEntries < 1 selects
// maxCompiledExpressionCacheEntries.
func newCompileCache(maxEntries int) *compileCache {
	if maxEntries < 1 {
		maxEntries = maxCompiledExpressionCacheEntries
	}
	return &compileCache{lru: lru.New(maxEntries)}
}

// get returns the cached program for key. A hit updates the entry's recency, which mutates the LRU,
// so an exclusive lock is taken.
func (c *compileCache) get(key expressionCacheKey) (*vm.Program, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.lru.Get(key)
	if !ok {
		return nil, false
	}
	program, ok := v.(*vm.Program)
	if !ok || program == nil {
		return nil, false
	}
	return program, true
}

// put stores program under key, evicting the least recently used entry when the cache is full.
func (c *compileCache) put(key expressionCacheKey, program *vm.Program) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lru.Add(key, program)
}
