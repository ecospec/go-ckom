package otel

import (
	"context"

	"github.com/ecospec/go-ckom/ckexec/ckotel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

type queryMetrics struct {
	duration metric.Float64Histogram
	count    metric.Int64Counter
	rows     metric.Int64Counter
	bytes    metric.Int64Counter
	errors   metric.Int64Counter
}

// NewMetrics constructs a ckotel.MetricsRecorder backed by OpenTelemetry meter
// instruments: db.client.operation.duration, ckom.client.operation.count,
// ckom.client.operation.rows, ckom.client.operation.bytes, and ckom.client.error.count.
func NewMetrics(meter metric.Meter) (ckotel.MetricsRecorder, error) {
	if meter == nil {
		return nil, nil
	}
	duration, err := meter.Float64Histogram(
		"db.client.operation.duration",
		metric.WithUnit("s"),
		metric.WithDescription("Duration of ClickHouse client operations."),
	)
	if err != nil {
		return nil, err
	}
	count, err := meter.Int64Counter(
		"ckom.client.operation.count",
		metric.WithUnit("{operation}"),
		metric.WithDescription("Number of ClickHouse client operations."),
	)
	if err != nil {
		return nil, err
	}
	rows, err := meter.Int64Counter(
		"ckom.client.operation.rows",
		metric.WithUnit("{row}"),
		metric.WithDescription("Number of rows read or written by ClickHouse client operations."),
	)
	if err != nil {
		return nil, err
	}
	bytesCounter, err := meter.Int64Counter(
		"ckom.client.operation.bytes",
		metric.WithUnit("By"),
		metric.WithDescription("Number of bytes read or written by ClickHouse client operations."),
	)
	if err != nil {
		return nil, err
	}
	errorsCounter, err := meter.Int64Counter(
		"ckom.client.error.count",
		metric.WithUnit("{error}"),
		metric.WithDescription("Number of failed ClickHouse client operations."),
	)
	if err != nil {
		return nil, err
	}
	return queryMetrics{
		duration: duration,
		count:    count,
		rows:     rows,
		bytes:    bytesCounter,
		errors:   errorsCounter,
	}, nil
}

func (m queryMetrics) RecordQuery(ctx context.Context, obs ckotel.MetricObservation) {
	attrs := otelAttributes(obs.Attributes)
	if obs.Mode != "" {
		attrs = append(attrs, attribute.String("db.query.mode", obs.Mode))
	}
	if obs.Transport != "" {
		attrs = append(attrs, attribute.String("ckom.transport", obs.Transport))
	}
	labels := metric.WithAttributeSet(attribute.NewSet(attrs...))

	m.duration.Record(ctx, max(obs.Duration.Seconds(), 0), labels)
	m.count.Add(ctx, 1, labels)
	if obs.HasRows {
		m.rows.Add(ctx, clampUint64(obs.Rows), labels)
	}
	if obs.Bytes > 0 {
		m.bytes.Add(ctx, clampUint64(obs.Bytes), labels)
	}
	if obs.Status == ckotel.StatusError {
		m.errors.Add(ctx, 1, labels)
	}
}
