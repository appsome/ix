package pubsub

import (
	"strings"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// Counters every broker keeps, labelled by the kind of topic: see count.
var (
	published = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pubsub_published_total",
		Help: "Payloads a process published, by topic up to its first colon.",
	}, []string{"topic"})
	received = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pubsub_received_total",
		Help: "Payloads that arrived from Redis, NATS or Postgres for this process's subscribers, by topic up to its first colon.",
	}, []string{"topic"})
	dropped = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pubsub_dropped_total",
		Help: "Payloads a subscriber missed because its channel was full, by topic up to its first colon.",
	}, []string{"topic"})
	connected = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pubsub_connected",
		Help: "1 while the broker reaches Redis or NATS, 0 while it does not; payloads published meanwhile can be lost.",
	})
)

// count adds one for topic. "session:42" and "session:43" share the counter of
// "session": a counter for every id would never be freed.
func count(counter *prometheus.CounterVec, topic string) {
	kind, _, _ := strings.Cut(topic, ":")
	counter.WithLabelValues(kind).Inc()
}
