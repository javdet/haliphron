package v1

import "regexp"

// MaxRateLimits bounds Usage.RateLimits, and MaxRateLimitPercent one reading:
// a subscription with extra usage switched on goes past 100.
const (
	MaxRateLimits       = 8
	MaxRateLimitPercent = 1000
)

var rateLimitWindow = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)

// RateLimit is how much of one window of a model subscription's allowance had
// been used when the agent last called the model.
type RateLimit struct {
	// Window is the provider's own name for it, for example five_hour or
	// seven_day.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^[a-z0-9_]+$`
	Window string `json:"window"`
	// UsedPercent is the share of the window's allowance that is used.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=1000
	UsedPercent int32 `json:"usedPercent"`
	// ResetsAt is when the window starts again, in seconds since the epoch.
	// +optional
	// +kubebuilder:validation:Minimum=0
	ResetsAt int64 `json:"resetsAt,omitempty"`
	// ObservedAt is when the agent was told, in seconds since the epoch. The
	// report that carries the reading can arrive much later.
	// +optional
	// +kubebuilder:validation:Minimum=0
	ObservedAt int64 `json:"observedAt,omitempty"`
}

// Valid reports whether the reading is within the limits above.
func (l RateLimit) Valid() bool {
	return rateLimitWindow.MatchString(l.Window) && l.UsedPercent >= 0 &&
		l.UsedPercent <= MaxRateLimitPercent && l.ResetsAt >= 0 && l.ResetsAt < 1<<33 &&
		l.ObservedAt >= 0 && l.ObservedAt < 1<<33
}
