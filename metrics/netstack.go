package metrics

import "github.com/prometheus/client_golang/prometheus"

var (
	NetstackPacketsReceivedTotal = factory.NewCounter(prometheus.CounterOpts{
		Namespace: namespace,
		Subsystem: "netstack",
		Name:      "packets_received_total",
		Help:      "Total packets read from TUN that are addressed to the netstack.",
	})

	NetstackPacketsSentTotal = factory.NewCounter(prometheus.CounterOpts{
		Namespace: namespace,
		Subsystem: "netstack",
		Name:      "packets_sent_total",
		Help:      "Total packets from the netstack successfully written to TUN.",
	})

	NetstackPacketsDroppedTotal = factory.NewCounterVec(prometheus.CounterOpts{
		Namespace: namespace,
		Subsystem: "netstack",
		Name:      "packets_dropped_total",
		Help:      "Total netstack packets dropped.",
	}, []string{"reason"})
)
