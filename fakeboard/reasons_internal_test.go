package fakeboard

import (
	"testing"

	"github.com/dursofabio/agent-daemon/arp"
)

func TestAssetUnavailableIsRetryable(t *testing.T) {
	if !retryable(arp.FailAssetUnavailable) || poisons(arp.FailAssetUnavailable) || !validFailureReason(arp.FailAssetUnavailable) {
		t.Fatal("asset_unavailable must be valid, retryable and not poisoning (README §5)")
	}
}
