package ingest

// Notice is what a write gives the browsers to know: a WebSocket topic and
// its payload. An apply function returns the notices of its write and
// publishes nothing itself; whoever commits the write publishes them, after
// the commit and never before it (Sink). Central publishes what it has
// stored — an edge never talks to browsers. The topic must be one a browser
// may subscribe to (ws.TopicAllowed); poller/ws_topics_test.go checks the
// topics the sources name.
type Notice struct {
	Topic string
	Data  any // the payload, as an in-process listener receives it
}

// Publisher sends a notice on to the browsers: *ws.Hub in the monolith.
// Declared here because ingest imports no network package (internal/fences).
type Publisher interface {
	Publish(topic string, data any)
}
