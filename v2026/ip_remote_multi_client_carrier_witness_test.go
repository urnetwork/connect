// A window candidate whose platform transport never registered sent its
// provider nothing, as a phone's candidates do while every carrier its budget
// holds is taken: the API generator says so, and the window does not book the
// unanswered evaluation against the provider (device stall 2026-12-08).
package connect

import (
	"context"
	"testing"
	"time"
)

// The window reads the capability by type assertion, so a production
// generator that lost it would silently restore the provider blame.
var _ MultiClientGeneratorCarrierWitness = (*ApiMultiClientGenerator)(nil)

// The API generator's answer follows its tracked transports: false only while
// every transport generation of a tracked client reports it never registered.
func TestApiGeneratorClientMayHaveConnectedFollowsTransportRegistration(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	newClient := func() *Client {
		client := NewClient(ctx, NewId(), NewNoContractClientOob(), closeWaitClientSettings())
		t.Cleanup(func() {
			client.Cancel()
			closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer closeCancel()
			if err := client.CloseAndWait(closeCtx); err != nil {
				t.Errorf("join client: %v", err)
			}
		})
		return client
	}
	generator := &ApiMultiClientGenerator{
		transports: map[*Client]*apiWindowClientTransport{},
	}
	track := func(transport apiWindowPlatformTransport, replacedMayHaveConnected bool) *Client {
		client := newClient()
		generator.transportLock.Lock()
		generator.transports[client] = &apiWindowClientTransport{
			createTime:               time.Now(),
			current:                  transport,
			replacedMayHaveConnected: replacedMayHaveConnected,
		}
		generator.transportLock.Unlock()
		return client
	}

	neverRegistered := track(&registrationWindowPlatformTransport{everConnected: false}, false)
	registered := track(&registrationWindowPlatformTransport{everConnected: true}, false)
	cannotSay := track(newFakeWindowPlatformTransport(false), false)
	replacedRegistered := track(&registrationWindowPlatformTransport{everConnected: false}, true)
	untracked := newClient()

	for _, c := range []struct {
		name   string
		client *Client
		want   bool
	}{
		{name: "never registered", client: neverRegistered, want: false},
		{name: "registered", client: registered, want: true},
		{name: "transport cannot say", client: cannotSay, want: true},
		{name: "an earlier generation registered", client: replacedRegistered, want: true},
		{name: "untracked", client: untracked, want: true},
	} {
		if got := generator.ClientMayHaveConnected(c.client); got != c.want {
			t.Errorf("%s: may have connected=%t want=%t", c.name, got, c.want)
		}
	}
}

// The device stall's path, through the real expansion pass, contract manager
// and send sequence: the contract is granted and the ping's frames are
// attempted, but the candidate's carrier never registers. When the ping
// deadline expires the provider is neither counted as failed nor cooled off,
// and the platform is not blamed either. Before the fix each such candidate
// cooled off a healthy provider for EvaluationFailureCooloff.
func TestEvaluationCarrierNeverRegisteredIsNotProviderFailure(t *testing.T) {
	checkEvaluationContractBoundary(t, evaluationContractCase{
		grant: true, contractBudget: 4 * time.Second, elapsed: 2 * time.Second,
		carrierWitness: true, carrierNeverRegistered: true,
	})
}

// The pass safety deadline reads the same carrier proof before it fails the
// candidate.
func TestEvaluationCarrierNeverRegisteredPassDeadlineIsNotProviderFailure(t *testing.T) {
	checkEvaluationContractBoundary(t, evaluationContractCase{
		grant: true, contractBudget: 4 * time.Second, elapsed: time.Second, expirePass: true,
		carrierWitness: true, carrierNeverRegistered: true,
	})
}

// A carrier that registered carried the ping toward the provider: its silence
// remains provider evidence, cooled off, with the witness consulted.
func TestEvaluationCarrierRegisteredSilentProviderRemainsProviderFailure(t *testing.T) {
	checkEvaluationContractBoundary(t, evaluationContractCase{
		grant: true, contractBudget: 4 * time.Second, elapsed: 2 * time.Second,
		carrierWitness: true,
	})
}
