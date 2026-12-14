package connect

// Client settings for a client whose peers' identity keys are vouched for by an
// operator api.
//
// The platform api publishes each client's long-lived identity key at the
// unauthenticated `/key/<client_id>` route and its signed registration history
// at `/key/<client_id>/history` (`GetClientKeyResult`,
// `GetClientKeyHistoryResult`). A client created against that api checks its
// peers against both routes. This file builds that configuration so that every
// client an application creates (a device's provider, its window clients, an
// application's own clients) gets the same verification instead of a copy that
// can drift. One copy is left, named on `NewOperatorClientSettings`. It uses
// nothing outside this package and the standard library.

import (
	"context"
	"fmt"
)

// ClientKeyHistoryRegistrationV2Query is the query a history request adds to
// say it reads registration v2 records (no network_id), which this package
// verifies (transfer_key_history.go). An api that has moved a peer to v2
// serves its v2 generations only to a request that asks for them, and answers
// any other request with an error status: an older verifier would refuse v2
// bytes as a contradiction, while an error is an availability failure that
// falls back to the contract key under its pin (DESIGNNOTES3 §5.3, §11).
const ClientKeyHistoryRegistrationV2Query = "registration=v2"

// Returns a copy of `settings`, or of `DefaultClientSettings()` when nil,
// completed and wired to verify peer identity keys against the operator api at
// `apiUrl`. The caller's settings are never modified.
//
// Copy: the struct is copied, and so are its nested `EncryptionSettings`,
// `SendBufferSettings`, `ReceiveBufferSettings`, `ForwardBufferSettings`,
// `ContractManagerSettings` and `WebRtcSettings`, so a later assignment to the
// result (a per-client budget, a per-client encryption mode) never writes
// through to the caller. Pointers inside those structs (budgets, the key pin
// store, stats) carry over and stay shared until the caller replaces them.
// Every other nested settings pointer is shared with the caller.
//
// Completion: a missing `SendBufferSettings`, `ReceiveBufferSettings` or
// `WebRtcSettings` is filled from the defaults, because memory sizing reads
// them before the client is created. Every supplied value and pointer-sharing
// choice is kept, and every other nested setting is left as supplied. A nil
// `EncryptionSettings` stays nil, and then neither fetcher below is installed.
//
// Verification, each installed only when the caller has not set its own:
//   - `NewPeerClientPublicKeyFetcher` reads `<apiUrl>/key/<peer_id>`. It is the
//     out-of-band cross-check of the key a contract carries, and the identity
//     source of a peer whose contracts carry none. Set a no-op fetcher to
//     disable it.
//   - `NewPeerClientKeyHistoryFetcher` reads `<apiUrl>/key/<peer_id>/history`,
//     the signed registration history that `EncryptionModeRequired` enforces
//     (DESIGNNOTES3). A failed fetch returns its error: the session treats that
//     as an availability failure, never as evidence of substitution.
//   - `NewPeerClientKeyListingFetcher` reads `<apiUrl>/key/<peer_id>` for the
//     post-quantum key the platform lists beside the Ed25519 key, which
//     `EncryptionModeRequired` checks (PQ-IDENTITY.md). A failed read returns
//     its error: the session retries it and never reads it as "no key".
//   - `NewPeerClientKeyHistoryResultFetcher` reads the same history route as
//     the whole answer, which for a PQ-on client asks for the platform's
//     post-quantum attestation of the history's head (G6, PLATFORM-AUTH.md
//     §11); installed only when the caller set neither history fetcher, and
//     used in place of `NewPeerClientKeyHistoryFetcher`. With it,
//     `PlatformAuthPolicy` is the strategy's, which checks the attestation.
//
// All are unauthenticated GETs through `clientStrategy`, made only when a
// session runs the fetcher. Both history fetchers ask for registration v2
// (ClientKeyHistoryRegistrationV2Query).
//
// The core sdk's private `newDeviceClientSettings` (device_local_provider.go)
// is a copy of this function with the same body. The sdk keeps it until it
// delegates here, which it can only do once this function has merged. Until
// then, a change to either has to be made to both.
func NewOperatorClientSettings(
	settings *ClientSettings,
	apiUrl string,
	clientStrategy *ClientStrategy,
) *ClientSettings {
	// Shallow-copy settings (and nested EncryptionSettings) so that
	// filling in defaults never mutates the caller's struct.
	var clientSettings ClientSettings
	if settings != nil {
		clientSettings = *settings
	} else {
		clientSettings = *DefaultClientSettings()
	}
	if clientSettings.EncryptionSettings != nil {
		encryptionSettings := *clientSettings.EncryptionSettings
		clientSettings.EncryptionSettings = &encryptionSettings
	}
	// copy the buffer settings structs too, so a caller-specific budget
	// assignment (a provider pair, per-window client stamps) never mutates
	// the caller's structs through the alias. the budget pointers inside
	// carry over, preserving sharing until a caller overwrites them.
	if clientSettings.SendBufferSettings != nil {
		sendBufferSettings := *clientSettings.SendBufferSettings
		clientSettings.SendBufferSettings = &sendBufferSettings
	}
	if clientSettings.ReceiveBufferSettings != nil {
		receiveBufferSettings := *clientSettings.ReceiveBufferSettings
		clientSettings.ReceiveBufferSettings = &receiveBufferSettings
	}
	if clientSettings.ForwardBufferSettings != nil {
		forwardBufferSettings := *clientSettings.ForwardBufferSettings
		clientSettings.ForwardBufferSettings = &forwardBufferSettings
	}
	if clientSettings.ContractManagerSettings != nil {
		contractManagerSettings := *clientSettings.ContractManagerSettings
		clientSettings.ContractManagerSettings = &contractManagerSettings
	}
	if clientSettings.WebRtcSettings != nil {
		webRtcSettings := *clientSettings.WebRtcSettings
		clientSettings.WebRtcSettings = &webRtcSettings
	}
	// A caller may intentionally provide a partial ClientSettings override.
	// Memory sizing dereferences these nested settings before the client is
	// created, so complete only the missing pieces here while preserving
	// every supplied value and pointer-sharing choice.
	defaults := DefaultClientSettings()
	if clientSettings.SendBufferSettings == nil {
		sendBufferSettings := *defaults.SendBufferSettings
		clientSettings.SendBufferSettings = &sendBufferSettings
	}
	if clientSettings.ReceiveBufferSettings == nil {
		receiveBufferSettings := *defaults.ReceiveBufferSettings
		clientSettings.ReceiveBufferSettings = &receiveBufferSettings
	}
	if clientSettings.WebRtcSettings == nil {
		webRtcSettings := *defaults.WebRtcSettings
		clientSettings.WebRtcSettings = &webRtcSettings
	}

	// Install the default out-of-band peer-key cross-check when none
	// is configured. Callers who want to disable the check can set a
	// no-op NewPeerClientPublicKeyFetcher in their settings.
	if clientSettings.EncryptionSettings != nil &&
		clientSettings.EncryptionSettings.NewPeerClientPublicKeyFetcher == nil {
		clientSettings.EncryptionSettings.NewPeerClientPublicKeyFetcher = func(peerId Id) func(context.Context) ([]byte, error) {
			url := fmt.Sprintf("%s/key/%s", apiUrl, peerId)
			return func(fetchCtx context.Context) ([]byte, error) {
				r, err := HttpGetWithStrategy(
					fetchCtx,
					clientStrategy,
					url,
					"",
					&GetClientKeyResult{},
					NewNoopApiCallback[*GetClientKeyResult](),
				)
				if err != nil {
					return nil, err
				}
				return r.PublicKey, nil
			}
		}
	}

	// a caller's own history fetcher is kept as the one the sessions use
	callerHistoryFetcher := clientSettings.EncryptionSettings != nil &&
		(clientSettings.EncryptionSettings.NewPeerClientKeyHistoryFetcher != nil ||
			clientSettings.EncryptionSettings.NewPeerClientKeyHistoryResultFetcher != nil)

	// Install the signed-identity resolver when none is configured. Unlike the
	// cross-check above this one is enforcing under `EncryptionModeRequired`:
	// it withholds the session cipher until the contract-supplied identity key
	// is corroborated against evidence the operator signed, and a verified
	// disagreement is terminal for that peer. See DESIGNNOTES3.
	if clientSettings.EncryptionSettings != nil &&
		clientSettings.EncryptionSettings.NewPeerClientKeyHistoryFetcher == nil {
		clientSettings.EncryptionSettings.NewPeerClientKeyHistoryFetcher = func(peerId Id) func(context.Context) ([][]byte, error) {
			url := fmt.Sprintf("%s/key/%s/history?%s", apiUrl, peerId, ClientKeyHistoryRegistrationV2Query)
			return func(fetchCtx context.Context) ([][]byte, error) {
				r, err := HttpGetWithStrategy(
					fetchCtx,
					clientStrategy,
					url,
					"",
					&GetClientKeyHistoryResult{},
					NewNoopApiCallback[*GetClientKeyHistoryResult](),
				)
				if err != nil {
					// an availability failure, never evidence of substitution
					return nil, err
				}
				return r.History, nil
			}
		}
	}

	// The same resolver as the whole answer, with the post-quantum attestation
	// of the history's head for a PQ-on client (G6), which the strategy's
	// policy checks.
	if clientSettings.EncryptionSettings != nil && !callerHistoryFetcher {
		clientSettings.EncryptionSettings.NewPeerClientKeyHistoryResultFetcher = NewApiPeerClientKeyHistoryResultFetcher(apiUrl, clientStrategy)
	}
	if clientSettings.EncryptionSettings != nil &&
		clientSettings.EncryptionSettings.PlatformAuthPolicy == nil &&
		clientStrategy != nil {
		clientSettings.EncryptionSettings.PlatformAuthPolicy = clientStrategy.PlatformAuthPolicy()
	}

	// Install the post-quantum identity listing when none is configured. Under
	// `EncryptionModeRequired` a session seals only once it holds the
	// platform's listing for the peer's Ed25519 key, and then checks the
	// post-quantum key listed beside it (PQ-IDENTITY.md). A failed read returns
	// its error, which the session retries and never reads as "no key".
	if clientSettings.EncryptionSettings != nil &&
		clientSettings.EncryptionSettings.NewPeerClientKeyListingFetcher == nil {
		clientSettings.EncryptionSettings.NewPeerClientKeyListingFetcher = NewApiPeerClientKeyListingFetcher(apiUrl, clientStrategy)
	}

	return &clientSettings
}

// A `NewPeerClientKeyHistoryResultFetcher` that reads
// `<apiUrl>/key/<peer_id>/history`, an unauthenticated GET through
// clientStrategy, made only when a session runs it. A PQ-on client (the
// strategy's PlatformAuthPolicy) asks for the post-quantum attestation of the
// history's head, naming the key-history signer certificates it holds; a
// PQ-off client asks for nothing.
func NewApiPeerClientKeyHistoryResultFetcher(apiUrl string, clientStrategy *ClientStrategy) func(peerId Id) func(context.Context) (*GetClientKeyHistoryResult, error) {
	return func(peerId Id) func(context.Context) (*GetClientKeyHistoryResult, error) {
		return func(fetchCtx context.Context) (*GetClientKeyHistoryResult, error) {
			url := fmt.Sprintf("%s/key/%s/history?%s", apiUrl, peerId, ClientKeyHistoryRegistrationV2Query)
			if clientStrategy != nil {
				if query := clientStrategy.PlatformAuthPolicy().SignatureRequestQuery(PlatformSignatureCheckKeyHistory); query != "" {
					url += "&" + query
				}
			}
			r, err := HttpGetWithStrategy(
				fetchCtx,
				clientStrategy,
				url,
				"",
				&GetClientKeyHistoryResult{},
				NewNoopApiCallback[*GetClientKeyHistoryResult](),
			)
			if err != nil {
				// an availability failure, never evidence of substitution
				return nil, err
			}
			return r, nil
		}
	}
}

// A `NewPeerClientKeyListingFetcher` that reads `<apiUrl>/key/<peer_id>`, an
// unauthenticated GET through clientStrategy, made only when a session runs it.
func NewApiPeerClientKeyListingFetcher(apiUrl string, clientStrategy *ClientStrategy) func(peerId Id) func(context.Context) (*PeerClientKeyListing, error) {
	return func(peerId Id) func(context.Context) (*PeerClientKeyListing, error) {
		url := fmt.Sprintf("%s/key/%s", apiUrl, peerId)
		return func(fetchCtx context.Context) (*PeerClientKeyListing, error) {
			r, err := HttpGetWithStrategy(
				fetchCtx,
				clientStrategy,
				url,
				"",
				&GetClientKeyResult{},
				NewNoopApiCallback[*GetClientKeyResult](),
			)
			if err != nil {
				// an availability failure, never "no key"
				return nil, err
			}
			return NewPeerClientKeyListing(r)
		}
	}
}
