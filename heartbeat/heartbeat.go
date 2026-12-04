package heartbeat

import (
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/gomodule/redigo/redis"
	"github.com/m-lab/go/host"
	v2 "github.com/m-lab/locate/api/v2"
	"github.com/m-lab/locate/memorystore"
	"github.com/m-lab/locate/metrics"
	"github.com/m-lab/locate/static"
)

var (
	errInvalidArgument = errors.New("argument is invalid")
	errPrometheus      = errors.New("error saving Prometheus entry")
)

type heartbeatStatusTracker struct {
	MemorystoreClient[v2.HeartbeatMessage]
	instances  map[string]v2.HeartbeatMessage
	mu         sync.RWMutex
	stop       chan struct{}
	done       chan struct{}
	lastUpdate time.Time
	// skippedImports counts the consecutive imports skipped because the
	// registry in Memorystore was drastically smaller. Protected by mu.
	skippedImports int
}

// MemorystoreClient is a client for reading and writing data in Memorystore.
// The interface takes in a type argument which specifies the types of values
// that are stored and can be retrived.
type MemorystoreClient[V any] interface {
	Put(key string, field string, value redis.Scanner, opts *memorystore.PutOptions) error
	GetAll() (map[string]V, error)
}

// NewHeartbeatStatusTracker returns a new StatusTracker implementation that uses
// a Memorystore client to cache (and later import) instance data from the Heartbeat Service.
// StopImport() must be called to release resources.
func NewHeartbeatStatusTracker(client MemorystoreClient[v2.HeartbeatMessage]) *heartbeatStatusTracker {
	h := &heartbeatStatusTracker{
		MemorystoreClient: client,
		instances:         make(map[string]v2.HeartbeatMessage),
		stop:              make(chan struct{}),
		done:              make(chan struct{}),
	}

	// Start import loop.
	go func(h *heartbeatStatusTracker) {
		ticker := time.NewTicker(static.MemorystoreExportPeriod)
		defer ticker.Stop()
		defer close(h.done)

		for {
			select {
			case <-h.stop:
				return
			case <-ticker.C:
				h.importMemorystore()
			}
		}
	}(h)

	return h
}

// RegisterInstance adds a new v2.Registration message to the Memorystore client and keeps it
// locally.
func (h *heartbeatStatusTracker) RegisterInstance(rm v2.Registration) error {
	hostname := rm.Hostname
	opts := &memorystore.PutOptions{WithExpire: true}
	if err := h.Put(hostname, "Registration", &rm, opts); err != nil {
		return fmt.Errorf("%w: failed to write Registration message to Memorystore", err)
	}

	h.registerInstance(hostname, rm)
	return nil
}

// UpdateHealth updates the v2.Health field for the instance in the Memorystore client and
// updates it locally.
func (h *heartbeatStatusTracker) UpdateHealth(hostname string, hm v2.Health) error {
	opts := &memorystore.PutOptions{FieldMustExist: "Registration", WithExpire: true}
	if err := h.Put(hostname, "Health", &hm, opts); err != nil {
		return fmt.Errorf("%w: failed to write Health message to Memorystore", err)
	}
	return h.updateHealth(hostname, hm)
}

// UpdatePrometheus updates the v2.Prometheus field for the instances.
func (h *heartbeatStatusTracker) UpdatePrometheus(hostnames, machines map[string]bool) error {
	var err error
	h.mu.Lock()
	defer h.mu.Unlock()

	for _, instance := range h.instances {
		pm := constructPrometheusMessage(instance, hostnames, machines)
		if pm != nil {
			updateErr := h.updatePrometheusMessage(instance, pm)

			if updateErr != nil {
				log.Printf("Failed to write Prometheus message for instance %s to Memorystore: %v", instance.Registration.Hostname, updateErr)
				err = errPrometheus
			}
		}
	}

	return err
}

// Instances returns a mapping of all the v2.HeartbeatMessage instance keys to
// their values.
func (h *heartbeatStatusTracker) Instances() map[string]v2.HeartbeatMessage {
	h.mu.RLock()
	defer h.mu.RUnlock()

	c := make(map[string]v2.HeartbeatMessage, len(h.instances))
	for k, v := range h.instances {
		c[k] = v
	}

	return c
}

// Ready reports whether the import to Memorystore has complete successfully
// within 2x the export period.
func (h *heartbeatStatusTracker) Ready() bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return time.Since(h.lastUpdate) <= 2*static.MemorystoreExportPeriod
}

// StopImport stops importing instance data from the Memorystore.
// It must be called to release resources.
func (h *heartbeatStatusTracker) StopImport() {
	close(h.stop)
	<-h.done
}

func (h *heartbeatStatusTracker) registerInstance(hostname string, rm v2.Registration) {
	h.mu.Lock()
	defer h.mu.Unlock()

	// Check if the instance has already been registered to avoid overwriting any
	// Health/Prometheus data that already exists.
	if instance, found := h.instances[hostname]; found {
		instance.Registration = &rm
		h.instances[hostname] = instance
		return
	}

	h.instances[hostname] = v2.HeartbeatMessage{Registration: &rm}
}

func (h *heartbeatStatusTracker) updateHealth(hostname string, hm v2.Health) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	if instance, found := h.instances[hostname]; found {
		instance.Health = &hm
		h.instances[hostname] = instance
		return nil
	}

	return fmt.Errorf("failed to find %s instance for health update", hostname)
}

// updatePrometheusMessage updates the v2.Prometheus field for a specific instance
// in Memorystore and locally.
func (h *heartbeatStatusTracker) updatePrometheusMessage(instance v2.HeartbeatMessage, pm *v2.Prometheus) error {
	hostname := instance.Registration.Hostname
	opts := &memorystore.PutOptions{FieldMustExist: "Registration", WithExpire: false}

	// Update in Memorystore.
	err := h.Put(hostname, "Prometheus", pm, opts)
	if err != nil {
		return err
	}

	// Update locally.
	instance.Prometheus = pm
	h.instances[hostname] = instance
	return nil
}

func (h *heartbeatStatusTracker) importMemorystore() {
	values, err := h.GetAll()

	if err != nil {
		metrics.ImportMemorystoreTotal.WithLabelValues(err.Error()).Inc()
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	h.lastUpdate = time.Now()

	if h.skipShrunkImport(len(values)) {
		metrics.ImportMemorystoreTotal.WithLabelValues("skipped-shrink").Inc()
		return
	}

	metrics.ImportMemorystoreTotal.WithLabelValues("OK").Inc()
	h.instances = values
	h.updateMetrics()
}

// skipShrunkImport reports whether an imported registry with size entries
// should be discarded in favor of the one held locally. An import is skipped
// when it has fewer than static.RegistryShrinkRatio times the local entries
// (e.g., keys expired while writes to Memorystore were stalled), for at most
// static.RegistryShrinkMaxSkips consecutive imports. After that the import is
// accepted, so that a real loss of instances is still reflected.
// The caller must hold h.mu.
func (h *heartbeatStatusTracker) skipShrunkImport(size int) bool {
	shrunk := float64(size) < static.RegistryShrinkRatio*float64(len(h.instances))
	if shrunk && h.skippedImports < static.RegistryShrinkMaxSkips {
		h.skippedImports++
		return true
	}

	h.skippedImports = 0
	return false
}

// updateMetrics updates a Prometheus Gauge with the number of healthy instances per
// experiment.
// Note that if an experiment is deleted (i.e., there are no more experiment instances),
// the metric will still report the last known count.
func (h *heartbeatStatusTracker) updateMetrics() {
	healthy := make(map[string]float64)
	for _, instance := range h.instances {
		if isHealthy(instance) {
			healthy[instance.Registration.Experiment]++
		}
	}

	for experiment, count := range healthy {
		metrics.LocateHealthStatus.WithLabelValues(experiment).Set(count)
	}
}

// constructPrometheusMessage constructs a v2.Prometheus message for a specific instance
// from a map of hostname/machine Prometheus data.
// If no information is available for the instance, it returns nil.
func constructPrometheusMessage(instance v2.HeartbeatMessage, hostnames, machines map[string]bool) *v2.Prometheus {
	if instance.Registration == nil {
		return nil
	}

	var hostHealthy, hostFound, machineHealthy, machineFound bool

	// Get Prometheus health data for the service hostname.
	hostname := instance.Registration.Hostname
	hostHealthy, hostFound = hostnames[hostname]

	// Get Prometheus health data for the machine.
	parts, err := host.Parse(hostname)
	if err == nil {
		machineHealthy, machineFound = machines[parts.String()]
	}

	// Create Prometheus health message.
	if hostFound || machineFound {
		// If Prometheus did not return any data about one of host or machine,
		// treat it as healthy.
		health := (!hostFound || hostHealthy) && (!machineFound || machineHealthy)
		return &v2.Prometheus{Health: health}
	}

	// If no Prometheus data is available for either the host or machine (both missing),
	// return nil. This case is treated the same way downstream as a healthy signal.
	return nil
}
