package driver

import "strings"

// IsMutatingAction returns true for browser actions that mutate application or session state.
func IsMutatingAction(action string) bool {
	switch strings.ToLower(strings.TrimSpace(action)) {
	case "click", "dblclick", "fill", "type", "set_value", "select", "check", "uncheck", "press",
		"open", "navigate", "goto", "auth_login", "reload", "back", "forward",
		"launch", "launch_cdp", "close_app":
		return true
	default:
		return false
	}
}

// IsSafeToAutoRetry enforces ADR-005: never blind-retry when outcome is unknown or retry is unsafe/unknown.
func IsSafeToAutoRetry(d Disposition) bool {
	return !d.OutcomeUnknown && d.Retry == RetrySafe
}

// IsRetryBlockedError returns true when ADR-005 forbids automatic retry for a disposition.
func IsRetryBlockedError(d Disposition) bool {
	return !IsSafeToAutoRetry(d)
}

// ClassifyDriverError maps driver exit codes, upstream error text, and timeouts to canonical ASY-* codes and ADR-005 dispositions.
func ClassifyDriverError(action string, exitCode int, errText string, timedOut bool) (string, Disposition) {
	lower := strings.ToLower(errText)
	mutating := IsMutatingAction(action)

	if containsAny(lower, "policy_denied", "perm_denied", "allowed-domains", "domain not allowed", "blocked by allowed domains") {
		return "ASY-DRV-POLICY", Disposition{
			Delivery: "rejected",
			Retry:    RetryUnsafe,
		}
	}

	if timedOut || containsAny(lower, "outcome_unknown", "page_wedged", "timed out", "timeout", "deadline exceeded") {
		if mutating {
			return "ASY-DRV-TIMEOUT", Disposition{
				Delivery:       "unknown",
				Retry:          RetryUnknown,
				OutcomeUnknown: true,
			}
		}
		return "ASY-DRV-TIMEOUT", Disposition{
			Delivery: "not_delivered",
			Retry:    RetrySafe,
		}
	}

	if containsAny(lower, "stale_ref", "snapshot_not_found", "stale element", "not found in snapshot") {
		return "ASY-RUN-LOCATOR", Disposition{
			Delivery: "not_delivered",
			Retry:    RetrySafe,
		}
	}

	if containsAny(lower, "covered by", "intercepts pointer events", "no element", "not found", "0 elements", "none match") {
		return "ASY-RUN-LOCATOR", Disposition{
			Delivery: "not_delivered",
			Retry:    RetrySafe,
		}
	}

	if mutating {
		return "ASY-DRV-ERR", Disposition{
			Delivery: "unknown",
			Retry:    RetryUnsafe,
		}
	}

	_ = exitCode
	return "ASY-DRV-ERR", Disposition{
		Delivery: "not_delivered",
		Retry:    RetrySafe,
	}
}

func containsAny(haystack string, needles ...string) bool {
	for _, needle := range needles {
		if strings.Contains(haystack, needle) {
			return true
		}
	}
	return false
}
