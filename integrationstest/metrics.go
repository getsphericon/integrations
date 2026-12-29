package integrationstest

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// RecordMetrics makes a meter provider that collects everything the process's one until the test
// ends, and returns a check of what was recorded since: nothing but the module's operation duration,
// with count calls under labels, and no metric holding a forbidden word. Call it before the registry
// is built.
func RecordMetrics(t *testing.T) func(labels string, count uint64, forbidden ...string) {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
	old := otel.GetMeterProvider()
	otel.SetMeterProvider(provider)
	t.Cleanup(func() { otel.SetMeterProvider(old) })

	return func(labels string, count uint64, forbidden ...string) {
		t.Helper()
		var collected metricdata.ResourceMetrics
		if err := reader.Collect(t.Context(), &collected); err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, scope := range collected.ScopeMetrics {
			for _, instrument := range scope.Metrics {
				names = append(names, instrument.Name)
				for _, word := range forbidden {
					if strings.Contains(fmt.Sprintf("%+v %+v", scope.Scope, instrument), word) {
						t.Errorf("the metric %s holds %q", instrument.Name, word)
					}
				}
				if instrument.Name != "sphericon.provider.operation.duration" {
					continue
				}
				histogram, ok := instrument.Data.(metricdata.Histogram[float64])
				if !ok || len(histogram.DataPoints) != 1 || histogram.DataPoints[0].Count != count ||
					histogram.DataPoints[0].Attributes.Encoded(attribute.DefaultEncoder()) != labels {
					t.Errorf("want %d calls with %s, got %+v", count, labels, histogram.DataPoints)
				}
			}
		}
		if len(names) != 1 || names[0] != "sphericon.provider.operation.duration" {
			t.Errorf("want the operation duration alone, got %v", names)
		}
	}
}
