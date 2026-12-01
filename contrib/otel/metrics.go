package otel

import (
	"context"
	"math"

	ckotel "github.com/MunMunMiao/go-ckom/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

type queryMetrics struct {
	duration    metric.Float64Histogram
	count, rows metric.Int64Counter
}

func NewMetrics(meter metric.Meter) (ckotel.Metrics, error) {
	if meter == nil {
		return nil, nil
	}
	duration, err := meter.Float64Histogram("db.client.operation.duration", metric.WithUnit("s"))
	if err != nil {
		return nil, err
	}
	count, err := meter.Int64Counter("ckom.client.operation.count")
	if err != nil {
		return nil, err
	}
	rows, err := meter.Int64Counter("ckom.client.operation.rows")
	if err != nil {
		return nil, err
	}
	return queryMetrics{duration: duration, count: count, rows: rows}, nil
}

func (m queryMetrics) ObserveQuery(ctx context.Context, sample ckotel.LatencySample) {
	labels := metric.WithAttributeSet(attribute.NewSet(otelAttributes(sample.Attributes)...))
	m.duration.Record(ctx, sample.Duration.Seconds(), labels)
	m.count.Add(ctx, 1, labels)
	if sample.HasRows {
		m.rows.Add(ctx, int64(min(sample.Rows, math.MaxInt64)), labels)
	}
}
