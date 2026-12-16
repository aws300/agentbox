package config

import (
	"errors"
	"time"
)

const (
	maxSessionTTL  = 8 * time.Hour
	maxLiveViewTTL = 300 * time.Second
)

// Quotas are the limits per quota key (docs/architecture.zh.md §8.2).
// Zero means no limit.
type Quotas struct {
	// MaxBoxes and MaxBrowsers are concurrent sessions.
	MaxBoxes    int `yaml:"max_boxes"`
	MaxBrowsers int `yaml:"max_browsers"`
	// SearchPerSecond and SearchBurst limit web search. The AgentCore
	// account default is 10 per second for the whole account.
	SearchPerSecond float64 `yaml:"search_per_second"`
	SearchBurst     int     `yaml:"search_burst"`
	// AgentPerMinute limits managed agent invocations.
	AgentPerMinute float64 `yaml:"agent_per_minute"`
	// NameRetention is how long a stopped box or browser keeps its name.
	// Default 10m.
	NameRetention Duration `yaml:"name_retention"`
	// CreateWait is how long a creation waits for a concurrent creation of
	// the same name before answering 503. Default 20s.
	CreateWait Duration `yaml:"create_wait"`
}

func (q *Quotas) validate() error {
	if q.MaxBoxes < 0 || q.MaxBrowsers < 0 || q.SearchPerSecond < 0 || q.AgentPerMinute < 0 {
		return errors.New("quotas: limits must not be negative")
	}

	return nil
}
