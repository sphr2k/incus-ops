package brokercontrol

import (
	"net/http"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/sphr2k/incus-ops/internal/brokercontrol/wire/v1/controlpbconnect"
)

func Handler(h controlpbconnect.BrokerControlHandler) http.Handler {
	return newHandler(h, false, nil)
}

// TCPHandler mounts the ConnectRPC BrokerControl service for the private
// TCP/mTLS management endpoint and rejects missing or unsupported wire versions.
func TCPHandler(h controlpbconnect.BrokerControlHandler) http.Handler {
	return newHandler(h, true, nil)
}

// TCPHandlerWithTrust enforces wire version validation and revalidates the
// peer's TLS certificate against the current rotatable trust snapshot on every
// request, preventing revoked peers from continuing on keep-alive connections.
func TCPHandlerWithTrust(h controlpbconnect.BrokerControlHandler, trust *PeerTrust) http.Handler {
	return newHandler(h, true, trust)
}

func newHandler(h controlpbconnect.BrokerControlHandler, requireWireVersion bool, trust *PeerTrust) http.Handler {
	server := connect.NewServer()
	controlpbconnect.RegisterBrokerControlHandler(server, h)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, server, connecthttp.WithReadMaxBytes(maxMessageBytes))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if trust != nil {
			if r.TLS == nil || trust.VerifyConnectionState(*r.TLS) != nil {
				w.Header().Set("Connection", "close")
				http.Error(w, "broker control peer is not enrolled", http.StatusForbidden)
				return
			}
		}
		version := r.Header.Get(WireVersionHeader)
		if version == "" {
			if requireWireVersion {
				http.Error(w, "unsupported broker control wire version", http.StatusBadRequest)
				return
			}
		} else if version != WireVersion {
			http.Error(w, "unsupported broker control wire version", http.StatusBadRequest)
			return
		}
		mux.ServeHTTP(w, r)
	})
}
