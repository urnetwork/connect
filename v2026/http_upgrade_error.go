// Upgrade policy consumes the same bounded original cause graph as the HTTP
// operation owner. Foreign Is/As methods never grant protocol permission.
package connect

import (
	"net/http"
)

// Preserve every actual refusal and its response transport causes. A nil,
// hard, canceled or incomplete graph prevents a fresh negotiation, and so
// does a terminal refusal, a 429 with Retry-After among them, whose wait a
// fresh negotiation at once would ignore.
func httpUpgradeFallbackCauses(err error) []*HTTPUpgradeError {
	causes := flattenHttpRequestCauses(err)
	if len(causes) == 0 {
		return nil
	}
	upgradeTs := make([]*HTTPUpgradeError, 0, len(causes))
	responseIo, transport := false, false
	for _, cause := range causes {
		upgrade, ok := cause.err.(*HTTPUpgradeError)
		if !ok {
			if cause.kind < 2 {
				return nil
			}
			transport = true
			continue
		}
		if upgrade == nil || upgrade.Terminal {
			return nil
		}
		responseIo = responseIo || upgrade.Reason == "response-io"
		upgradeTs = append(upgradeTs, upgrade)
	}
	if transport && !responseIo {
		return nil
	}
	return upgradeTs
}

// Any genuine authorization refusal stops the logical negotiation, and so
// does a 429, which asked the client to wait, with Retry-After or without: the
// platform's limit on the device's address refuses its other routes alike
// (transport_retry_after.go). A 429 without Retry-After still leaves its own
// attempt a fresh negotiation (httpUpgradeFallbackCauses), a refusal of h1+
// that may be about h1+. Only a complete graph of those refusals can exempt an
// attempted route from failure.
func httpUpgradeTerminalCauses(err error) (terminal, refusalOnly bool) {
	causes := flattenHttpRequestCauses(err)
	refusalOnly = len(causes) != 0
	for _, cause := range causes {
		if upgrade, ok := cause.err.(*HTTPUpgradeError); ok && upgrade != nil && (upgrade.Terminal || upgrade.StatusCode == http.StatusTooManyRequests) {
			terminal = true
		} else {
			refusalOnly = false
		}
	}
	return
}
