package incusapi

import "context"

// DaemonPID returns fresh process evidence from the pinned endpoint. In
// cluster mode the response must identify the member scoped by this client.
func (c *Client) DaemonPID(ctx context.Context) int {
	server, _, err := c.server.WithContext(ctx).GetServer()
	if err != nil || server == nil || server.Auth != "trusted" || server.Public ||
		server.Environment.ServerPid <= 0 ||
		server.Environment.ServerClustered != c.clustered ||
		server.Environment.ServerName != c.serverName {
		return 0
	}
	return server.Environment.ServerPid
}
