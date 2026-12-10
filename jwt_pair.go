package connect

// The two-key alg of api's tokens (§7.8; owner decision 821), as a holder reads a token: api signs the network and
// client tokens of every client minted admin_refused, a sidecar's and a forwarding window's among them, with an
// RSA-PSS signature followed by an ML-DSA-65 one over the JWS signing input. A holder never verifies its own token,
// api does, but golang-jwt's unverified parse refuses a token whose alg names no registered method, so without this
// ParseByJwtUnverified, ClientAuth.ClientId and every other unverified parse in a process that links connect (sdk's,
// sidecar's device, sn's and proxy's) would refuse such a token.
//
// The method only names the alg: it signs nothing and verifies nothing, so a verifying parse that reaches it refuses
// the token. It is registered at init only where no method is registered under the alg, so a process that verifies
// the pair (server's session and oauth register their own) keeps its own whatever the order of the inits.

import (
	"errors"

	gojwt "github.com/golang-jwt/jwt/v5"
)

// The protected alg of a pair-signed token.
const byJwtAlgPair = "PS256+ML-DSA-65"

// Only api signs or checks a pair's two signatures.
var errByJwtPairUnverifiable = errors.New("a PS256+ML-DSA-65 token is neither signed nor verified here")

func init() {
	registerByJwtPairUnverified()
}

// Registers the read-only method unless a method is registered under the alg already.
func registerByJwtPairUnverified() {
	if gojwt.GetSigningMethod(byJwtAlgPair) != nil {
		return
	}
	gojwt.RegisterSigningMethod(byJwtAlgPair, func() gojwt.SigningMethod {
		return byJwtSigningMethodPairUnverified{}
	})
}

// The alg's method for an unverified parse. Stateless.
type byJwtSigningMethodPairUnverified struct{}

func (self byJwtSigningMethodPairUnverified) Alg() string {
	return byJwtAlgPair
}

func (self byJwtSigningMethodPairUnverified) Sign(signingString string, key any) ([]byte, error) {
	return nil, errByJwtPairUnverifiable
}

func (self byJwtSigningMethodPairUnverified) Verify(signingString string, sig []byte, key any) error {
	return errByJwtPairUnverifiable
}
