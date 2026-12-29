package connect

import (
	"encoding/json"
	"testing"
	"time"
)

// The carrier listing decodes by the server's wire names.
func TestFindProviderCarriersResultDecodesTheListing(t *testing.T) {
	var result FindProviderCarriersResult
	err := json.Unmarshal([]byte(`{"carriers": [{"carrier_id": "as64496", "name": "Synthetic Mobile", "provider_count": 12}]}`), &result)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Carriers) != 1 || *result.Carriers[0] != (ProviderCarrier{CarrierId: "as64496", Name: "Synthetic Mobile", ProviderCount: 12}) {
		t.Fatalf("carriers = %+v", result.Carriers)
	}
	locationId := NewId()
	body, err := json.Marshal(FindProviderCarriersArgs{LocationId: &locationId})
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatal(err)
	}
	if _, ok := decoded["location_group_id"]; ok || decoded["location_id"] != locationId.String() {
		t.Fatalf("args encoded %s", body)
	}
}

// A device's unique exit decodes by the server's wire names, and a refusal
// carries the flag the device acts on.
func TestClientExitResultDecodesTheExitAndTheRefusal(t *testing.T) {
	exitId, providerClientId, locationId := NewId(), NewId(), NewId()
	body := `{"exit": {"exit_id": "` + exitId.String() + `", "provider_client_id": "` + providerClientId.String() + `", "country_code": "us", "region": "California", "city": "Palo Alto", "exit_since": "2026-12-07T20:00:00Z", "state": "replacing", "state_reason": "offline", "replace_mode": "auto", "exit_class": "residential", "location_id": "` + locationId.String() + `", "poll_seconds": 15}}`
	var result ClientExitResult
	if err := json.Unmarshal([]byte(body), &result); err != nil {
		t.Fatal(err)
	}
	exit := result.Exit
	if exit == nil || exit.ExitId != exitId || exit.ProviderClientId != providerClientId || exit.CountryCode != "us" || exit.City != "Palo Alto" ||
		!exit.ExitSince.Equal(time.Date(2026, 12, 7, 20, 0, 0, 0, time.UTC)) || exit.State != "replacing" || exit.StateReason != "offline" ||
		exit.ReplaceMode != "auto" || exit.ExitClass != "residential" || exit.LocationId == nil || *exit.LocationId != locationId || exit.PollSeconds != 15 || result.Error != nil {
		t.Fatalf("exit = %+v", exit)
	}

	var refused ClientExitResult
	if err := json.Unmarshal([]byte(`{"error": {"message": "A unique exit IP is a UR Pro feature.", "upgrade_required": true}}`), &refused); err != nil {
		t.Fatal(err)
	}
	if refused.Exit != nil || refused.Error == nil || !refused.Error.UpgradeRequired || refused.Error.NoUniqueSupply || refused.Error.RateLimited {
		t.Fatalf("refusal = %+v", refused)
	}

	encoded, err := json.Marshal(ClientExitArgs{ExitClass: "residential", Replace: "manual"})
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded) != 2 || decoded["exit_class"] != "residential" || decoded["replace"] != "manual" {
		t.Fatalf("args encoded %s", encoded)
	}
}
