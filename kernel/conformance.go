package kernel

import (
	"encoding/json"
	"fmt"
)

// ConformanceEntry declares how fully one operation is supported, and names the tests that
// prove it. `nexus-dev check` verifies these against the code, so a claim can't drift from
// what's actually built and tested.
type ConformanceEntry struct {
	Level      Level    `json:"level"`
	Gaps       string   `json:"gaps,omitempty"`
	SDKTests   []string `json:"sdkTests,omitempty"`   // Real-SDK tests in test/e2e.
	ErrorTests []string `json:"errorTests,omitempty"` // Tests of its error cases, in the service package.
	// Required only for LevelFull.
	Languages  map[string]string `json:"languages,omitempty"` // Language to test name.
	Fixture    string            `json:"fixture,omitempty"`   // A recorded response from the real cloud.
	ParityTest string            `json:"parityTest,omitempty"`
}

// Conformance is a service's conformance.json. An operation that isn't listed is LevelNone.
type Conformance struct {
	Operations map[string]ConformanceEntry `json:"operations"`
}

// ParseConformance reads a conformance.json file.
func ParseConformance(data []byte) (Conformance, error) {
	var c Conformance
	if err := json.Unmarshal(data, &c); err != nil {
		return c, fmt.Errorf("read conformance data: %w", err)
	}
	return c, nil
}

// MustLevels returns the level of each declared operation. It panics on bad data, because it
// runs on a file embedded at build time, and CI already rejects a bad one.
func MustLevels(data []byte) map[string]Level {
	c, err := ParseConformance(data)
	if err != nil {
		panic(err)
	}
	levels := make(map[string]Level, len(c.Operations))
	for name, entry := range c.Operations {
		levels[name] = entry.Level
	}
	return levels
}
