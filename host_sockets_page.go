//go:build js && sidecar_page

package connect

// ur.io's page program (sidecar's sidecar_page leg). A browser opens no socket for a page: its requests are the browser's
// fetch (net_http_platform_js.go) and its transport the browser's WebSocket (transport_carrier_ws_js.go). Each path that
// begins with a socket of its own ends at this constant, so that the linker leaves out what is behind it: QUIC and HTTP/3,
// the Chrome hello, the extender and VLESS carriers and the local route.
//
// The other js programs keep them: one may run a local nat over a dialer of its own.
const hostOpensSockets = false
