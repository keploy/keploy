package integrations

import "net"

// CallArrivalResetter is implemented by proxy connection wrappers that track
// per-request arrival timestamps so parsers handling one-way no-response
// commands (such as MySQL COM_STMT_CLOSE or COM_STMT_SEND_LONG_DATA) clear the
// finished command's stamp before reading the next request.
type CallArrivalResetter interface {
	ResetCallArrival()
}

// ResetCallArrival clears any pending per-request arrival timestamp on conn,
// unwrapping nested net.Conn wrappers when present.
func ResetCallArrival(conn net.Conn) {
	for c := conn; c != nil; {
		if r, ok := c.(CallArrivalResetter); ok {
			r.ResetCallArrival()
			return
		}
		switch u := c.(type) {
		case interface{ Unwrap() net.Conn }:
			c = u.Unwrap()
		case interface{ NetConn() net.Conn }:
			c = u.NetConn()
		default:
			return
		}
	}
}
