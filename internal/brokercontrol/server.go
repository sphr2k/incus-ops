package brokercontrol

import (
	"net/http"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/sphr2k/incus-ops/internal/brokercontrol/wire/v1/controlpbconnect"
)

func Handler(h controlpbconnect.BrokerControlHandler) http.Handler {
	server := connect.NewServer()
	controlpbconnect.RegisterBrokerControlHandler(server, h)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, server, connecthttp.WithReadMaxBytes(maxMessageBytes))
	return mux
}
