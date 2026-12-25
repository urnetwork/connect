//go:build !(js && sidecar_page)

package connect

// Whether this program can open a socket. False in ur.io's page alone (host_sockets_page.go).
const hostOpensSockets = true
