package connect

import (
	"encoding/base64"
	"errors"
	"fmt"
	"testing"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"
)

// A synthetic pair-signed token with the claims given: api's header and a signature of the pair's length, an RSA-3072
// one (384 bytes) then an ML-DSA-65 one (3,309), which nothing here checks.
func testByJwtPair(claims string) string {
	signature := make([]byte, 384+3309)
	for i := range signature {
		signature[i] = byte(i)
	}
	return base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"PS256+ML-DSA-65","kid":"pair-synthetic","typ":"JWT"}`)) + "." +
		base64.RawURLEncoding.EncodeToString([]byte(claims)) + "." +
		base64.RawURLEncoding.EncodeToString(signature)
}

// An admin_refused client's token, pair-signed (§7.8), reads unverified as any other does, through
// ParseByJwtUnverified, ClientAuth.ClientId and golang-jwt's own ParseUnverified.
func TestByJwtPairReadsUnverified(t *testing.T) {
	networkId, clientId := NewId(), NewId()
	expireTime := time.Unix(1_900_000_000, 0)
	byJwt := testByJwtPair(fmt.Sprintf(`{"network_id":%q,"client_id":%q,"network_name":"synthetic","exp":%d}`,
		networkId, clientId, expireTime.Unix()))

	parsed, err := ParseByJwtUnverified(byJwt)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.NetworkId != networkId || parsed.ClientId != clientId || parsed.NetworkName != "synthetic" || !parsed.ExpireTime.Equal(expireTime) {
		t.Fatalf("%+v", parsed)
	}
	clientAuth := &ClientAuth{ByJwt: byJwt}
	if authClientId, err := clientAuth.ClientId(); err != nil || authClientId != clientId {
		t.Fatal(authClientId, err)
	}
	claims := gojwt.MapClaims{}
	token, _, err := gojwt.NewParser().ParseUnverified(byJwt, claims)
	if err != nil {
		t.Fatal(err)
	}
	if token.Method.Alg() != byJwtAlgPair || claims["client_id"] != clientId.String() || len(token.Signature) != 384+3309 {
		t.Fatal(token.Method.Alg(), claims, len(token.Signature))
	}
}

// Nothing here verifies or signs a pair token: a verifying parse refuses it, whatever key it is handed.
func TestByJwtPairNeitherVerifiesNorSigns(t *testing.T) {
	byJwt := testByJwtPair(fmt.Sprintf(`{"client_id":%q}`, NewId()))
	for _, key := range []any{nil, []byte("synthetic"), "synthetic"} {
		_, err := gojwt.Parse(byJwt, func(*gojwt.Token) (any, error) {
			return key, nil
		})
		if !errors.Is(err, gojwt.ErrTokenSignatureInvalid) || !errors.Is(err, errByJwtPairUnverifiable) {
			t.Fatalf("%v: %v", key, err)
		}
	}
	_, err := gojwt.NewWithClaims(gojwt.GetSigningMethod(byJwtAlgPair), gojwt.MapClaims{}).SignedString([]byte("synthetic"))
	if !errors.Is(err, errByJwtPairUnverifiable) {
		t.Fatal(err)
	}
}

// A method registered under the alg before connect's init stays, as a process that verifies the pair needs.
func TestByJwtPairRegistrationKeepsAnEarlierMethod(t *testing.T) {
	registered := gojwt.GetSigningMethod(byJwtAlgPair)
	t.Cleanup(func() {
		gojwt.RegisterSigningMethod(byJwtAlgPair, func() gojwt.SigningMethod {
			return registered
		})
	})
	earlier := &testByJwtPairEarlierMethod{name: "earlier"}
	gojwt.RegisterSigningMethod(byJwtAlgPair, func() gojwt.SigningMethod {
		return earlier
	})
	registerByJwtPairUnverified()
	if method := gojwt.GetSigningMethod(byJwtAlgPair); method != earlier {
		t.Fatalf("%T replaced the earlier method", method)
	}
}

// A verifier's own method, as server's oauth registers under the alg.
type testByJwtPairEarlierMethod struct {
	byJwtSigningMethodPairUnverified
	name string
}
