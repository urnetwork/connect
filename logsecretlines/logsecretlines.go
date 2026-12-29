// The lines that the tests of a log's scrubs and masks read, all of them made up:
// connect's of ScrubLogSecretsFunc, the sdk's of its exports and log uploads, and
// the server's of its copy of an upload. Each way that a source writes a secret is
// in one place, so a case added here is read by every one of them. For tests alone.
package logsecretlines

import (
	"encoding/json"
	"strings"
)

// Made-up secrets, in the forms that the sources and the services give them.
const (
	AuthCode           = "7QKD2M4XWZ5RTLB3VNCJ6HYPAG"
	Signature          = "0x9f8e7d6c5b4a39281706f5e4d3c2b1a09f8e7d6c5b4a39281706f5e4d3c2b1a0"
	StripeClientSecret = "pi_3SyntheticIntentAA_secret_SyntheticKey0123456789"
	WgKey              = "c3ludGhldGljIGtleSBieXRlcywgbm90IHJlYWwhISE="
	SignedProxyId      = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	OauthCode          = "4/0AbCdEfGhIjKlMnOpQrStUvWx"
	Invite             = "ur-invite-abcdefghijklmnopqrstuvwxy2-abcdefghijklmnopqrstuvwxyz234567abcdefghijklmnopqrst"
	ApiKey             = "urn_0123456789ABCDEFGHIJKLMNOPQRSTUV0123456789ABCDEFGHIJ"
	Seedphrase         = "abandon ability able about above absent absorb abstract absurd abuse access accident"
	SymKey             = "0f1e2d3c4b5a69788796a5b4c3d2e1f00f1e2d3c4b5a69788796a5b4c3d2e1f0"
)

type SecretLine struct {
	Line   string
	Secret string
	// what stays before and after the secret
	Before string
	After  string
}

func quotedJson(text string, depth int) string {
	for range depth {
		quoted, _ := json.Marshal(text)
		text = string(quoted)
	}
	return text
}

// Each way a source writes a secret, and what stays of the line: everything but the
// secret. A line has one secret.
func WithSecret() []SecretLine {
	return []SecretLine{
		// a platform's log, in logcat's form
		{"12-20 10:11:12.131  4242  4242 I Tag: open https://ur.io/c?auth_code=" + AuthCode + "&guest=1", AuthCode, "ur.io/c?auth_code=", "&guest=1"},
		{"12-20 10:11:12.131  4242  4242 I Tag: open ur://bittensor-sign-message?address=5Synthetic&signature=" + Signature + "&purpose=connect", Signature, "&signature=", "&purpose=connect"},
		{"12-20 10:11:12.131  4242  4242 I Tag: open ur://oauth/apple?state=synthetic&code=" + OauthCode, OauthCode, "state=synthetic&code=", ""},
		{"12-20 10:11:12.131  4242  4242 E Tag: Unterminated object at character 32 of {\"blockchain\":\"bittensor\",\"signature\":\"" + Signature + "\" \"x\"}", Signature, "\"blockchain\":\"bittensor\",\"signature\":\"", "\" \"x\"}"},
		{"12-20 10:11:12.131  4242  4242 I chromium: [INFO:CONSOLE(12)] \"ready\", source: https://ur.io/app/pay-sheet?cs=" + StripeClientSecret + "&pk=pk_live_synthetic&plan=yearly (12)", StripeClientSecret, "/app/pay-sheet?cs=", "&pk=pk_live_synthetic&plan=yearly (12)"},
		// links
		{`Get "https://api.example/x?auth_code=` + AuthCode + `": EOF`, AuthCode, "?auth_code=", `": EOF`},
		{"open https://ur.io/home?resetCode=0123456789abcdef0123456789abcdef.", "0123456789abcdef0123456789abcdef", "?resetCode=", "."},
		{"open ur://x#auth_code=" + AuthCode, AuthCode, "#auth_code=", ""},
		{"next=%2Fapp%3Fauth_code%3D" + AuthCode + "%26pay%3Dcoins", AuthCode, "%3Fauth_code%3D", "%26pay%3Dcoins"},
		{"next=%2Fapp%3Fpay%3Dcoins%26auth_code%3D" + AuthCode, AuthCode, "%26auth_code%3D", ""},
		{`{"url":"https://ur.io/c?guest=1\u0026auth_code=` + AuthCode + `"}`, AuthCode, `\u0026auth_code=`, `"}`},
		{"href=https://ur.io/c?guest=1&amp;auth_code=" + AuthCode + "&amp;pay=coins", AuthCode, "&amp;auth_code=", "&amp;pay=coins"},
		// json, and json in a json string
		{`{"auth_code":"` + AuthCode + `","uses":1}`, AuthCode, `{"auth_code":"`, `","uses":1}`},
		{`{"auth_code": "` + AuthCode + `", "uses": 1}`, AuthCode, `{"auth_code": "`, `", "uses": 1}`},
		{"body " + quotedJson(`{"verify_code":"123456","uses":1}`, 1), "123456", `\"verify_code\":\"`, `\",\"uses\":1}"`},
		{"body " + quotedJson(`{"verify_code":"123456","uses":1}`, 2), "123456", `\\\"verify_code\\\":\\\"`, `\\\",\\\"uses\\\":1}`},
		{`{"password":"a \"quoted\" word, and more","uses":1}`, `a \"quoted\" word, and more`, `{"password":"`, `","uses":1}`},
		{`{"seedphrase":"` + Seedphrase + `"}`, Seedphrase, `{"seedphrase":"`, `"}`},
		{`{"verify_code":123456,"uses":1}`, "123456", `{"verify_code":`, `,"uses":1}`},
		{`cut short {"uses":1,"client_secret":"` + StripeClientSecret, StripeClientSecret, `,"client_secret":"`, ""},
		// printed structs, bundles and data classes
		{"args AuthCodeLoginArgs{AuthCode:" + AuthCode + ",}", AuthCode, "{AuthCode:", ",}"},
		{"args &{AuthCode:" + AuthCode + " Uses:1}", AuthCode, "{AuthCode:", " Uses:1}"},
		{"extras Bundle[{auth_code=" + AuthCode + ", guest=1}]", AuthCode, "{auth_code=", ", guest=1}]"},
		{"proof BittensorProof(address=5Synthetic, signature=" + Signature + ")", Signature, ", signature=", ")"},
		{"args SeedphraseArgs{Seedphrase:" + Seedphrase + ",Name:x,}", Seedphrase, "{Seedphrase:", ",Name:x,}"},
		{"args &{Seedphrase:" + Seedphrase + " NetworkName:x}", Seedphrase, "{Seedphrase:", " NetworkName:x}"},
		{"token=QUJDREVGR0hJSktMTU5PUFFS0w== done", "QUJDREVGR0hJSktMTU5PUFFS0w==", "token=", " done"},
		// lines written by hand, and config files
		{"dial refused, password: hunter2", "hunter2", "password: ", ""},
		{"password = hunter2", "hunter2", "password = ", ""},
		{"password: Hunter:2pass kept", "Hunter:2pass", "password: ", " kept"},
		{"[login]Password : hunter2, retry", "hunter2", "Password : ", ", retry"},
		{"password: \"hunter2 and more\" kept", "hunter2 and more", "password: \"", "\" kept"},
		{"{ user: 'alice', password: 'hunter2' }", "hunter2", "password: '", "' }"},
		{"{'user': 'alice', 'password': 'hunter2'}", "hunter2", "'password': '", "'}"},
		{"db.password=a=b=c kept", "a=b=c", "db.password=", " kept"},
		{"mnemonic: " + Seedphrase, Seedphrase, "mnemonic: ", ""},
		{"token = " + AuthCode, AuthCode, "token = ", ""},
		{"PASSWORD\t= hunter2", "hunter2", "PASSWORD\t= ", ""},
		{"password\t:\thunter2\tkept", "hunter2", "password\t:\t", "\tkept"},
		{"passphrase: correct horse battery", "correct horse battery", "passphrase: ", ""},
		{"recovery_code: " + Seedphrase, Seedphrase, "recovery_code: ", ""},
		{`{"refresh_token":"` + AuthCode + `","expires_in":3600}`, AuthCode, `"refresh_token":"`, `","expires_in":3600}`},
		{"VaultTotp{TotpSecret:" + AuthCode + " Digits:6}", AuthCode, "TotpSecret:", " Digits:6}"},
		{"otpauth://totp/ur?secret=" + AuthCode + "&digits=6", AuthCode, "?secret=", "&digits=6"},
		{`{"secret_base32":"MFRGG"}`, "MFRGG", `"secret_base32":"`, `"}`},
		{`{"tls_crypt_v2_key":"-----BEGIN OpenVPN key-----\nc3lu\n"}`, `-----BEGIN OpenVPN key-----\nc3lu\n`, `"tls_crypt_v2_key":"`, `"}`},
		{`{"client_key":"-----BEGIN PRIVATE KEY-----\nc3lu\n"}`, `-----BEGIN PRIVATE KEY-----\nc3lu\n`, `"client_key":"`, `"}`},
		{`{"password_history":["a]b","hunter2"],"kept":[1]}`, `"a]b","hunter2"`, `"password_history":[`, `],"kept":[1]}`},
		{"{PasswordHistory:[hunter1 hunter2] Kept:[1]}", "hunter1 hunter2", "PasswordHistory:[", "] Kept:[1]}"},
		{"signature: " + Signature + ", again", Signature, "signature: ", ", again"},
		{"PrivateKey = " + WgKey, WgKey, "PrivateKey = ", ""},
		{"PresharedKey = " + WgKey + "\n", WgKey, "PresharedKey = ", "\n"},
		{"private_key=" + WgKey, WgKey, "private_key=", ""},
		{`{"config":"[Interface]\nPrivateKey = ` + WgKey + `\nAddress = 10.0.0.2"}`, WgKey, `\nPrivateKey = `, `\nAddress = 10.0.0.2"}`},
		{`{"msg":"password: \"hunter2\", again"}`, "hunter2", `password: \"`, `\", again"}`},
		// a link's login, and a hosted proxy's signed id, which is its login or its host
		{"proxy socks5://alice:hunter2pass@10.0.0.1:1080 up", "hunter2pass", "socks5://alice:", "@10.0.0.1:1080 up"},
		{"proxy socks5h://alice%40example.com:p@ss@10.0.0.1:1080", "p@ss", "socks5h://alice%40example.com:", "@10.0.0.1:1080"},
		{"proxy socks5://alice@example.com:hunter2pass@10.0.0.1:1080", "hunter2pass", "socks5://alice@example.com:", "@10.0.0.1:1080"},
		{"proxy http://alice@long-company-name.example:hunter2pass@10.0.0.1:80", "hunter2pass", "http://alice@long-company-name.example:", "@10.0.0.1:80"},
		{"redis://:hunter2pass@localhost/0", "hunter2pass", "redis://:", "@localhost/0"},
		{`{"socks_proxy_url":"socks5h:\/\/alice:hunter2pass@10.0.0.1:1080"}`, "hunter2pass", `socks5h:\/\/alice:`, `@10.0.0.1:1080"}`},
		{"next=socks5%3A%2F%2Falice%3Ahunter2pass%4010.0.0.1%3A1080", "hunter2pass", "%2F%2Falice%3A", "%4010.0.0.1%3A1080"},
		{"proxy socks5h://" + SignedProxyId + ":@proxy.example:1080", SignedProxyId, "socks5h://", ":@proxy.example:1080"},
		{"proxy http://" + SignedProxyId + "@proxy.example:80", SignedProxyId, "http://", "@proxy.example:80"},
		{"proxy https://" + strings.ToLower(SignedProxyId) + ".proxy.example:443", strings.ToLower(SignedProxyId), "https://", ".proxy.example:443"},
		{"open wss://proxy.example/device-rpc?proxy=" + SignedProxyId, SignedProxyId, "?proxy=", ""},
		// headers
		{"Authorization: Bearer opaque-Token.1", "opaque-Token.1", "Authorization: Bearer ", ""},
		{"map[Accept:[*/*] Authorization:[Bearer " + AuthCode + "]]", AuthCode, "Authorization:[Bearer ", "]]"},
		{`{"authorization":["Bearer ` + AuthCode + `"]}`, AuthCode, `["Bearer `, `"]}`},
		{"curl -H 'Authorization: Basic YWxpY2U6aHVudGVy' x", "YWxpY2U6aHVudGVy", "Basic ", "' x"},
		{"Proxy-Authorization: Basic YTpi", "YTpi", "Basic ", ""},
		{"authorization: " + AuthCode, AuthCode, "authorization: ", ""},
		{"sent Bearer " + AuthCode + " to it", AuthCode, "sent Bearer ", " to it"},
		{"sent Basic dXNlcjpwYXNz to it", "dXNlcjpwYXNz", "sent Basic ", " to it"},
		{"Cookie: theme=; session=s3cr3t", "s3cr3t", "Cookie: theme=; session=", ""},
		{"curl -H 'Cookie: session=s3cr3t' x", "s3cr3t", "Cookie: session=", "' x"},
		{"map[Accept:[*/*] Set-Cookie:[session=s3cr3t; Path=/; Max-Age=3600; HttpOnly]]", "s3cr3t", "session=", "; Path=/; Max-Age=3600; HttpOnly]]"},
		{`{"set-cookie":"session=s3cr3t; Domain=ur.example; Secure","kept":1}`, "s3cr3t", `"session=`, `; Domain=ur.example; Secure","kept":1}`},
		{`Cookie: session="s3cr3t"; theme=`, "s3cr3t", `session="`, `"; theme=`},
		{"cookie: " + AuthCode, AuthCode, "cookie: ", ""},
		{"https://store.example/drop?X-Amz-Signature=" + AuthCode + "&n=1", AuthCode, "X-Amz-Signature=", "&n=1"},
		{"X-Api-Key: " + AuthCode, AuthCode, "X-Api-Key: ", ""},
		// the ones that carry their own name
		{"stripe refused " + StripeClientSecret + " today", StripeClientSecret, "stripe refused ", " today"},
		{"join https://ur.io/c#" + Invite, Invite, "ur.io/c#", ""},
		{"key ur-authkey-" + Invite[len("ur-invite-"):] + "#QUJDREVGR0g= used", "ur-authkey-" + Invite[len("ur-invite-"):] + "#QUJDREVGR0g=", "key ", " used"},
		{"header " + ApiKey + "\n", ApiKey, "header ", "\n"},
		// json in a link, whose quotes are encoded, and a WalletConnect link
		{"open https://ur.io/x?state=%7B%22auth_code%22%3A%22" + AuthCode + "%22%2C%22uses%22%3A1%7D", AuthCode, "%22auth_code%22%3A%22", "%22%2C%22uses%22%3A1%7D"},
		{"open https://ur.io/x?state={%22verify_code%22:%22123456%22,%22uses%22:1}", "123456", "%22verify_code%22:%22", "%22,%22uses%22:1}"},
		{"open https://ur.io/x?state=%7B%22verify_code%22%3A%20123456%2C%22uses%22%3A1%7D&n=1", "123456", "%22verify_code%22%3A%20", "%2C%22uses%22%3A1%7D&n=1"},
		{"open https://ur.io/x?state=%7B%22password%22%3A%22it's%2C%20a%20%5C%22b%5C%22%22%7D", "it's%2C%20a%20%5C%22b%5C%22", "%22password%22%3A%22", "%22%7D"},
		{"open https://ur.io/x?state=%7b%22refresh_token%22%3a%22" + AuthCode, AuthCode, "%22refresh_token%22%3a%22", ""},
		{"pair wc:0123456789abcdef@2?relay-protocol=irn&symKey=" + SymKey, SymKey, "&symKey=", ""},
		{"open ur://wc?uri=wc%3A0123456789abcdef%402%3FsymKey%3D" + SymKey + "%26relay-protocol%3Dirn", SymKey, "%3FsymKey%3D", "%26relay-protocol%3Dirn"},
	}
}

// Lines that name a code, a token or a key and have no secret, which stay as they are.
func WithoutSecret() []string {
	return []string{
		"[net]http GET https://ur.io/x?page=2 = 404 status code 404",
		"rpc error: code = Unavailable desc = transport is closing",
		"rpc error: code=13 desc=internal",
		"wallet connect: error: code=4001",
		"open https://ur.io/x?code=404&error=not_found",
		"open https://ur.io/x?error_code=insufficient_balance_2&code=not_a_member",
		`{"country_code":"US","status_code":200,"error_code":"rate_limited_24h","code":"network_not_found_404"}`,
		`{"code":"sidecar_team_seat_limit_2026","message":"No seat is free"}`,
		"location CountryCode:US Code:DE country_code=CH region_code=ZH01234567890123456",
		`{"token_type":"bearer","tokens":123456789012345678,"token_id":"synthetic-0123456789","has_password":true}`,
		"invalid token: expected 3 parts, got 1234567890123456",
		"token: refresh in 300s", "token=refresh", "tokens=128000", "signature=ed25519", "signature:invalid", "secret=missing",
		"password: required", "password = expired", "Password: Missing.", "Authorization: missing", "Authorization: Bearer missing",
		"password: must have 12 characters", "password: too short", "password: can't be empty", "Authorization: Bearer token is expired",
		"{UserAuth:a Password: NetworkName:synthetic}", "password= name=synthetic", "PrivateKey = ", "mnemonic: none",
		"cookie: none set", "Cookie: missing", "Set-Cookie: session=; Path=/account/2026/12/23; Expires=Wed, 23 Dec 2026", "cookies=3 cookie_count=12",
		"password: (none)", "password: ", "passphrase: required", "recovery_code: missing", "refresh_token: expired", `{"password_history":[]}`, `{"totp":{"digits":6}}`,
		"password hunter2", "token " + AuthCode, "pin=1234", "user_code=ABCD-EFGH", "http2=on ipv6=off sha256=0 v2_key=0", "https://ur.io/x?key=network_name&auth=none",
		"authorization: denied by policy_2026_12_23", "the Basic plan, Basic authentication and a Bearer token", "signature: ed25519",
		"a hosted proxy at https://api.proxy.example:8443/x and [2001:db8::1]:1080, see https://ur.io:443/a@b",
		"postgres://alice:xxxxx@10.0.0.1/x", "https://alice@example.com/x", "mailto:alice@example.com", "git@example.com:a/b.git",
		"open https://ur.io/x?proxy=on", "at a.b.c(D.java:12) 12:00:00.123 1.2.3.4:443 = x :  = y",
		"password=true", "Password:,", "AuthCode:<nil>", `{"password":"","verify_code":null,"seedphrase":false}`,
		"no auth code for the crypto checkout: Too many requests",
		"key=0123456789abcdef0123456789abcdef idempotency_key=0123456789abcdef0123456789abcdef",
		"burn_policy_version_20261223_0123456789 return_0123456789abcdef",
		"client_secret_name keeps _secret_ apart: my_secret_word",
		"ur-invite- and ur-connect/2026.12.22 and ur-engine-0123456789abcdef",
		"transfer.go:1234] [t]send window 128 rtt 23ms backlog=0 drops=0",
		"= : ? & % %3 %3D _ u ur ur- \" \\\" \\u0026",
		"open https://ur.io/x?state=%7B%22country_code%22%3A%22US%22%2C%22code%22%3A%22not_a_member%22%2C%22token%22%3Anull%7D",
		"open https://ur.io/x?state={%22token%22:%22refresh%20it%20in%20300%20seconds%22,%22password%22:%22%22}", "%22%3A%22 %22:%22 %22token%22%3A", "wc:0123456789abcdef@2?symKey=missing",
	}
}
