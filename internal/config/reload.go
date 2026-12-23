package config

import "reflect"

// What a reload can change.
//
// A reload applies the settings that are read per request: the primary and canary URLs, the canary weight (adding
// or removing the canary included), the shadow's URL, sample_percent and methods, and both breakers. A breaker
// whose settings or upstream URL changed starts over, closed, since its counts were about something else.
//
// Everything else sizes something built once at startup, so it needs a restart: the listen addresses (the sockets
// are already open), the timeouts (they are baked into the upstream transport), whether there is a shadow at all
// (its workers and client are started with the gateway; set sample_percent to 0 to stop mirroring without a
// restart), and the shadow's timeout, body limits, workers, queue and compare settings.

// RestartRequired lists the settings that differ between running and next but take effect only after a restart,
// by their names in the config file. A reload to next applies everything else and keeps these as they are.
func RestartRequired(running, next *Config) []string {
	var changed []string
	check := func(name string, differ bool) {
		if differ {
			changed = append(changed, name)
		}
	}

	check("listen", running.Listen != next.Listen)
	check("metrics_listen", running.MetricsListen != next.MetricsListen)
	check("timeouts", running.Timeouts != next.Timeouts)

	switch a, b := running.Shadow, next.Shadow; {
	case (a == nil) != (b == nil):
		check("shadow", true)
	case a != nil:
		check("shadow.timeout", a.Timeout != b.Timeout)
		check("shadow.max_body_bytes", a.MaxBodyBytes != b.MaxBodyBytes)
		check("shadow.workers", a.Workers != b.Workers)
		check("shadow.queue_size", a.QueueSize != b.QueueSize)
		check("shadow.max_queued_bytes", a.MaxQueuedBytes != b.MaxQueuedBytes)
		check("shadow.max_queue_wait", a.MaxQueueWait != b.MaxQueueWait)
		check("shadow.compare", !reflect.DeepEqual(a.Compare, b.Compare))
	}
	return changed
}
