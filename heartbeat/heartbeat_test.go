package heartbeat

import (
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/m-lab/locate/static"

	"github.com/go-test/deep"
	"github.com/gomodule/redigo/redis"
	"github.com/m-lab/go/testingx"
	v2 "github.com/m-lab/locate/api/v2"
	"github.com/m-lab/locate/connection/testdata"
	"github.com/m-lab/locate/heartbeat/heartbeattest"
	"github.com/m-lab/locate/memorystore"
	"github.com/m-lab/locate/metrics"
	prometheus "github.com/prometheus/client_model/go"
)

var (
	fakeDC       = &heartbeattest.FakeMemorystoreClient
	fakeErrDC    = &heartbeattest.FakeErrorMemorystoreClient
	testMachine  = "mlab1-lga00.mlab-sandbox.measurement-lab.org"
	testHostname = "ndt-" + testMachine
)

func TestRegisterInstance_PutError(t *testing.T) {
	h := NewHeartbeatStatusTracker(fakeErrDC)
	defer h.StopImport()

	err := h.RegisterInstance(*testdata.FakeRegistration.Registration)

	if !errors.Is(err, heartbeattest.FakeError) {
		t.Errorf("RegisterInstance() error: %+v, want: %+v", err, heartbeattest.FakeError)
	}
}

func TestRegisterInstance_Success(t *testing.T) {
	h := NewHeartbeatStatusTracker(fakeDC)
	defer h.StopImport()

	hbm := testdata.FakeRegistration
	err := h.RegisterInstance(*hbm.Registration)

	if err != nil {
		t.Errorf("RegisterInstance() error: %+v, want: nil", err)
	}

	if diff := deep.Equal(h.instances[hbm.Registration.Hostname], hbm); diff != nil {
		t.Errorf("RegisterInstance() failed to register; got: %+v. want: %+v",
			h.instances[hbm.Registration.Hostname], &hbm)
	}
}

func TestRegisterInstanceTwice(t *testing.T) {
	h := NewHeartbeatStatusTracker(fakeDC)
	defer h.StopImport()

	// Register once.
	reg := testdata.FakeRegistration.Registration
	err := h.RegisterInstance(*reg)
	testingx.Must(t, err, "failed to register instance")

	// Set health.
	err = h.UpdateHealth(testdata.FakeHostname, v2.Health{Score: 1.0})
	testingx.Must(t, err, "failed to update health")

	// Re-register.
	newReg := v2.Registration(*testdata.FakeRegistration.Registration)
	newReg.Site = "foo"
	err = h.RegisterInstance(newReg)

	got := h.instances[reg.Hostname]
	if got.Registration.Site != "foo" {
		t.Errorf("RegisterInstance() failed to re-register; got: %+v, want: %+v", got.Registration.Site, "foo")
	}

	if got.Health.Score != 1.0 {
		t.Errorf("RegisterInstance() changed health; got: %+v, want: %+v", got.Health.Score, "foo")
	}
}

func TestUpdateHealth_UpdateError(t *testing.T) {
	h := NewHeartbeatStatusTracker(fakeErrDC)
	defer h.StopImport()

	hm := testdata.FakeHealth.Health
	err := h.UpdateHealth(testdata.FakeHostname, *hm)

	if !errors.Is(err, heartbeattest.FakeError) {
		t.Errorf("UpdateHealth() error: %+v, want: %+v", err, heartbeattest.FakeError)
	}
}

func TestUpdateHealth_LocalError(t *testing.T) {
	h := NewHeartbeatStatusTracker(fakeDC)
	defer h.StopImport()

	hm := testdata.FakeHealth.Health
	err := h.UpdateHealth(testdata.FakeHostname, *hm)

	if err == nil {
		t.Error("UpdateHealth() error: nil, want: !nil")
	}
}

func TestUpdateHealth_Success(t *testing.T) {
	h := NewHeartbeatStatusTracker(fakeDC)
	defer h.StopImport()

	err := h.RegisterInstance(*testdata.FakeRegistration.Registration)
	testingx.Must(t, err, "failed to register instance")

	hm := testdata.FakeHealth.Health
	err = h.UpdateHealth(testdata.FakeHostname, *hm)

	if err != nil {
		t.Errorf("UpdateHealth() error: %+v, want: !nil", err)
	}

	if diff := deep.Equal(h.instances[testdata.FakeHostname].Health, hm); diff != nil {
		t.Errorf("UpdateHealth() failed to update health; got: %+v, want: %+v",
			h.instances[testdata.FakeHostname].Health, hm)
	}
}

func TestUpdatePrometheus_PutError(t *testing.T) {
	h := heartbeatStatusTracker{
		MemorystoreClient: fakeErrDC,
		instances: map[string]v2.HeartbeatMessage{
			testHostname: {
				Registration: &v2.Registration{
					Hostname: testHostname,
				},
			},
		},
	}
	hostnames := map[string]bool{testHostname: true}
	machines := map[string]bool{testMachine: true}

	err := h.UpdatePrometheus(hostnames, machines)

	if !errors.Is(err, errPrometheus) {
		t.Errorf("UpdatePrometheus() err: %v, want: %v", err, errPrometheus)
	}
}

func TestUpdatePrometheus_Success(t *testing.T) {
	h := heartbeatStatusTracker{
		MemorystoreClient: fakeDC,
		instances: map[string]v2.HeartbeatMessage{
			testHostname: {
				Registration: &v2.Registration{
					Hostname: testHostname,
				},
			},
		},
	}
	hostnames := map[string]bool{testHostname: true}
	machines := map[string]bool{testMachine: true}

	err := h.UpdatePrometheus(hostnames, machines)

	if err != nil {
		t.Errorf("UpdatePrometheus() err: %v, want: nil", err)
	}
}

func TestInstances(t *testing.T) {
	h := NewHeartbeatStatusTracker(fakeDC)
	h.StopImport()

	hbm := testdata.FakeRegistration
	h.RegisterInstance(*hbm.Registration)

	instances := h.Instances()
	expected := map[string]v2.HeartbeatMessage{testdata.FakeHostname: testdata.FakeRegistration}
	if diff := deep.Equal(instances, expected); diff != nil {
		t.Errorf("Instances() got: %+v, want: %+v", instances, expected)
	}

}

func TestInstancesCopy(t *testing.T) {
	h := NewHeartbeatStatusTracker(fakeDC)
	h.StopImport()

	// Add a new instance with nil v2.Health.
	hbm := testdata.FakeRegistration
	h.RegisterInstance(*hbm.Registration)

	// Get copy of instances and verify that v2.Health field is nil.
	instances := h.Instances()
	if instances[testdata.FakeHostname].Health != nil {
		t.Errorf("Instances() got: %+v, want: nil", instances[testdata.FakeHostname].Health)
	}

	// Update v2.Health for the instance in the tracker.
	h.UpdateHealth(testdata.FakeHostname, *testdata.FakeHealth.Health)
	instancesWithUpdate := h.Instances()
	if instancesWithUpdate[testdata.FakeHostname].Health == nil {
		t.Errorf("Instances() got: nil, want: %+v", instancesWithUpdate[testdata.FakeHostname].Health)
	}

	// Verify original copy of instances did not get updated.
	if instances[testdata.FakeHostname].Health != nil {
		t.Errorf("Instances() got: %+v, want: nil", instances[testdata.FakeHostname].Health)
	}
}

func TestImportMemorystore(t *testing.T) {
	fdc := &heartbeattest.FakeMemorystoreClient
	h := NewHeartbeatStatusTracker(fdc)
	if h.Ready() {
		t.Errorf("importMemorystore() Ready too soon; got %s, want over: %s", time.Since(h.lastUpdate), 2*static.MemorystoreExportPeriod)
	}
	defer h.StopImport()

	fdc.FakeAdd(testdata.FakeHostname, testdata.FakeRegistration)
	h.importMemorystore()

	expected := map[string]v2.HeartbeatMessage{testdata.FakeHostname: testdata.FakeRegistration}
	if diff := deep.Equal(h.instances, expected); diff != nil {
		t.Errorf("importMemorystore() failed to import; got: %+v, want: %+v", h.instances,
			expected)
	}

	if !h.Ready() {
		t.Errorf("importMemorystore() not Ready; got %s, want under: %s", time.Since(h.lastUpdate), 2*static.MemorystoreExportPeriod)
	}
}

// fakeImportClient is a MemorystoreClient whose GetAll result can be replaced
// between imports.
type fakeImportClient struct {
	values map[string]v2.HeartbeatMessage
}

func (c *fakeImportClient) Put(key string, field string, value redis.Scanner, opts *memorystore.PutOptions) error {
	return nil
}

func (c *fakeImportClient) GetAll() (map[string]v2.HeartbeatMessage, error) {
	return c.values, nil
}

// fakeRegistry returns a registry with n distinct instances.
func fakeRegistry(n int) map[string]v2.HeartbeatMessage {
	r := make(map[string]v2.HeartbeatMessage, n)
	for i := 0; i < n; i++ {
		hostname := fmt.Sprintf("ndt-mlab%d-lga00.mlab-sandbox.measurement-lab.org", i)
		r[hostname] = v2.HeartbeatMessage{Registration: &v2.Registration{Hostname: hostname}}
	}
	return r
}

func importStatusCount(status string) float64 {
	metric := &prometheus.Metric{}
	metrics.ImportMemorystoreTotal.WithLabelValues(status).Write(metric)
	return metric.GetCounter().GetValue()
}

func TestImportMemorystore_ShrinkGuard(t *testing.T) {
	// Each step imports a registry of the given size. A step's want is the
	// number of instances served after the import.
	type step struct {
		size int
		want int
	}
	tests := []struct {
		name        string
		steps       []step
		wantSkipped float64
	}{
		{
			name:  "normal-import-swaps",
			steps: []step{{10, 10}, {12, 12}, {10, 10}},
		},
		{
			name:  "empty-start-accepts-anything",
			steps: []step{{0, 0}, {0, 0}, {100, 100}},
		},
		{
			name:  "small-shrink-applied",
			steps: []step{{10, 10}, {8, 8}, {5, 5}},
		},
		{
			name:        "drastic-shrink-skipped",
			steps:       []step{{10, 10}, {4, 10}, {0, 10}},
			wantSkipped: 2,
		},
		{
			name:        "recovery-swaps",
			steps:       []step{{10, 10}, {0, 10}, {9, 9}},
			wantSkipped: 1,
		},
		{
			name:        "bound-reached-accepts-shrunk",
			steps:       []step{{10, 10}, {4, 10}, {4, 10}, {4, 10}, {4, 4}},
			wantSkipped: 3,
		},
		{
			name:        "bound-reached-accepts-empty",
			steps:       []step{{10, 10}, {0, 10}, {0, 10}, {0, 10}, {0, 0}},
			wantSkipped: 3,
		},
		{
			name: "normal-import-resets-counter",
			steps: []step{{10, 10}, {0, 10}, {0, 10}, {10, 10},
				{0, 10}, {0, 10}, {0, 10}, {0, 0}},
			wantSkipped: 5,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fic := &fakeImportClient{}
			h := NewHeartbeatStatusTracker(fic)
			h.StopImport()

			skipped := importStatusCount("skipped-shrink")
			for i, s := range tt.steps {
				fic.values = fakeRegistry(s.size)
				h.lastUpdate = time.Time{}
				h.importMemorystore()

				if got := len(h.Instances()); got != s.want {
					t.Errorf("importMemorystore() step %d (size %d) got: %d instances, want: %d", i, s.size, got, s.want)
				}
				if !h.Ready() {
					t.Errorf("importMemorystore() step %d (size %d) not Ready", i, s.size)
				}
			}

			if got := importStatusCount("skipped-shrink") - skipped; got != tt.wantSkipped {
				t.Errorf("importMemorystore() skipped imports got: %f, want: %f", got, tt.wantSkipped)
			}
		})
	}
}

func TestImportMemorystore_ShrinkGuardLocalUpdates(t *testing.T) {
	fic := &fakeImportClient{values: fakeRegistry(10)}
	h := NewHeartbeatStatusTracker(fic)
	h.StopImport()
	h.importMemorystore()

	// A skipped import keeps the local registry, which still takes updates.
	fic.values = map[string]v2.HeartbeatMessage{}
	h.importMemorystore()
	h.RegisterInstance(*testdata.FakeRegistration.Registration)
	err := h.UpdateHealth(testdata.FakeHostname, *testdata.FakeHealth.Health)
	if err != nil {
		t.Fatalf("UpdateHealth() err: %v, want: nil", err)
	}

	instances := h.Instances()
	if len(instances) != 11 {
		t.Errorf("Instances() got: %d instances, want: 11", len(instances))
	}
	if instances[testdata.FakeHostname].Health == nil {
		t.Errorf("Instances() got: nil Health, want: %+v", testdata.FakeHealth.Health)
	}
}

func TestUpdateMetrics(t *testing.T) {
	tests := []struct {
		name       string
		instances  map[string]v2.HeartbeatMessage
		experiment string
		want       float64
	}{
		{
			name: "success",
			instances: map[string]v2.HeartbeatMessage{
				testdata.FakeHostname: {
					Registration: testdata.FakeRegistration.Registration,
					Health:       testdata.FakeHealth.Health,
				},
			},
			experiment: testdata.FakeRegistration.Registration.Experiment,
			want:       1,
		},
		{
			name:       "no-metrics",
			instances:  map[string]v2.HeartbeatMessage{},
			experiment: "",
			want:       0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := heartbeatStatusTracker{
				instances: tt.instances,
			}

			metrics.LocateHealthStatus.Reset()
			h.updateMetrics()

			metric := &prometheus.Metric{}
			gauge := metrics.LocateHealthStatus.With(map[string]string{"experiment": tt.experiment})
			gauge.Write(metric)
			got := metric.GetGauge().GetValue()

			if got != tt.want {
				t.Errorf("updateMetrics() failed; got: %f want %f", got, tt.want)
			}
		})
	}
}

func TestGetPrometheusMessage(t *testing.T) {
	tests := []struct {
		name      string
		hostnames map[string]bool
		machines  map[string]bool
		reg       *v2.Registration
		want      *v2.Prometheus
	}{
		{
			name:      "nil-registration",
			hostnames: map[string]bool{testHostname: true},
			machines:  map[string]bool{testMachine: true},
			reg:       nil,
			want:      nil,
		},
		{
			name:      "both-empty",
			hostnames: map[string]bool{},
			machines:  map[string]bool{},
			reg: &v2.Registration{
				Hostname: testHostname,
			},
			want: nil,
		},
		{
			name:      "only-hostnames",
			hostnames: map[string]bool{testHostname: true},
			machines:  map[string]bool{},
			reg: &v2.Registration{
				Hostname: testHostname,
			},
			want: &v2.Prometheus{Health: true},
		},
		{
			name:      "only-machines",
			hostnames: map[string]bool{},
			machines:  map[string]bool{testMachine: true},
			reg: &v2.Registration{
				Hostname: testHostname,
			},
			want: &v2.Prometheus{Health: true},
		},
		{
			name:      "both-unhealthy",
			hostnames: map[string]bool{testHostname: false},
			machines:  map[string]bool{testMachine: false},
			reg: &v2.Registration{
				Hostname: testHostname,
			},
			want: &v2.Prometheus{Health: false},
		},
		{
			name:      "only-hostname-unhealthy",
			hostnames: map[string]bool{testHostname: false},
			machines:  map[string]bool{testMachine: true},
			reg: &v2.Registration{
				Hostname: testHostname,
			},
			want: &v2.Prometheus{Health: false},
		},
		{
			name:      "only-machine-unhealthy",
			hostnames: map[string]bool{testHostname: true},
			machines:  map[string]bool{testMachine: false},
			reg: &v2.Registration{
				Hostname: testHostname,
			},
			want: &v2.Prometheus{Health: false},
		},
		{
			name:      "both-healthy",
			hostnames: map[string]bool{testHostname: true},
			machines:  map[string]bool{testMachine: true},
			reg: &v2.Registration{
				Hostname: testHostname,
			},
			want: &v2.Prometheus{Health: true},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			i := v2.HeartbeatMessage{Registration: tt.reg}
			pm := constructPrometheusMessage(i, tt.hostnames, tt.machines)

			if !reflect.DeepEqual(pm, tt.want) {
				t.Errorf("getPrometheusMessage() got: %v, want: %v", pm, tt.want)
			}
		})
	}
}
