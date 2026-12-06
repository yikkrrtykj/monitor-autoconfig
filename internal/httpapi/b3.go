package httpapi

// b3Routes are the B3 routes after Ping (players, topology, unified
// snapshot, SSE, system health).
func b3Routes(s *Server) []Route {
	var out []Route
	out = append(out, playerRoutes(s)...)
	out = append(out, topologyRoutes(s)...)
	out = append(out, liveRoutes(s)...)
	return out
}
