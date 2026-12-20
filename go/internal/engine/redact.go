package engine

import (
	"sort"
	"strings"
	"sync"

	"github.com/yyx462/sql-buddy/go/internal/security"
)

const shortestRedactableSecret = 4

type secrets struct {
	mu     sync.RWMutex
	values []string
}

func (s *secrets) add(values ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	known := make(map[string]bool, len(s.values))
	for _, v := range s.values {
		known[v] = true
	}
	for _, v := range values {
		if len(v) < shortestRedactableSecret || known[v] {
			continue
		}
		known[v] = true
		s.values = append(s.values, v)
	}
	sort.Slice(s.values, func(i, j int) bool { return len(s.values[i]) > len(s.values[j]) })
}

func (s *secrets) clean(text string) string {
	s.mu.RLock()
	for _, v := range s.values {
		text = strings.ReplaceAll(text, v, "***")
	}
	s.mu.RUnlock()
	return security.SanitizeText(text)
}
