// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package auditexport sends Ruralz Control's committed audit entries to
// the audit sink across TB-14 (docs/architecture/10-observability.md
// "Control plane observability"): OpenTelemetry logs over OTLP/gRPC and
// TLS, through a dedicated exporter apart from the telemetry pipeline,
// one log record per entry. An export succeeds only when the sink accepts
// every record: an OTLP partial success is a failure, which the caller
// retries from the Control Store, so delivery is at least once and
// receivers deduplicate on the ruralz.audit.index attribute.
package auditexport

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"time"

	collogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	common "go.opentelemetry.io/proto/otlp/common/v1"
	logs "go.opentelemetry.io/proto/otlp/logs/v1"
	resource "go.opentelemetry.io/proto/otlp/resource/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/ravindu-rev/ruralz/internal/netaddr"
	"github.com/ravindu-rev/ruralz/internal/tlsconf"
)

// Attribute keys of an exported record.
const (
	AttrSeq    = "ruralz.audit.seq"
	AttrIndex  = "ruralz.audit.index"
	AttrAction = "ruralz.audit.action"
	AttrResult = "ruralz.audit.result"
)

// scopeName is the instrumentation scope of the records.
const scopeName = "github.com/ravindu-rev/ruralz/internal/control/audit"

// Record is one committed audit entry.
type Record struct {
	Seq    uint64
	Index  uint64
	At     time.Time
	Action string
	Result string
	// Data is the entry's canonical JSON, the record's body.
	Data []byte
}

// Options configure an Exporter.
type Options struct {
	// Endpoint is the https URL of the audit sink.
	Endpoint string
	// CAFile, when set, holds the PEM CAs the sink's certificate chains
	// to, in place of the system roots.
	CAFile string
	// ServerID and Version name the exporting replica.
	ServerID, Version string
}

// Exporter exports audit records.
type Exporter struct {
	conn   *grpc.ClientConn
	client collogs.LogsServiceClient
	res    *resource.Resource
}

// New builds an Exporter; it dials nothing until the first export.
func New(o Options) (*Exporter, error) {
	ep, err := netaddr.ParseOTLPEndpoint(o.Endpoint)
	if err != nil {
		return nil, fmt.Errorf("audit.otlp.endpoint: %w", err)
	}
	if ep.Scheme != "https" {
		return nil, errors.New("audit.otlp.endpoint: the audit sink is an https endpoint")
	}
	var roots *x509.CertPool
	if o.CAFile != "" {
		pem, err := os.ReadFile(o.CAFile)
		if err != nil {
			return nil, fmt.Errorf("audit.otlp.caFile: %w", err)
		}
		roots = x509.NewCertPool()
		if !roots.AppendCertsFromPEM(pem) {
			return nil, errors.New("audit.otlp.caFile holds no PEM certificate")
		}
	}
	conn, err := grpc.NewClient(ep.Target, grpc.WithTransportCredentials(credentials.NewTLS(tlsconf.Client(roots))))
	if err != nil {
		return nil, fmt.Errorf("audit sink connection: %w", err)
	}
	str := func(k, v string) *common.KeyValue {
		return &common.KeyValue{Key: k, Value: &common.AnyValue{Value: &common.AnyValue_StringValue{StringValue: v}}}
	}
	return &Exporter{
		conn: conn, client: collogs.NewLogsServiceClient(conn),
		res: &resource.Resource{Attributes: []*common.KeyValue{
			str("service.name", "ruralz-control"), str("service.instance.id", o.ServerID), str("service.version", o.Version),
		}},
	}, nil
}

// Export sends records in one request; a partial success is an error.
func (e *Exporter) Export(ctx context.Context, recs []Record) error {
	if len(recs) == 0 {
		return nil
	}
	lrs := make([]*logs.LogRecord, 0, len(recs))
	now := uint64(time.Now().UnixNano())
	for _, r := range recs {
		lrs = append(lrs, &logs.LogRecord{
			TimeUnixNano: uint64(r.At.UnixNano()), ObservedTimeUnixNano: now,
			SeverityNumber: logs.SeverityNumber_SEVERITY_NUMBER_INFO, SeverityText: "INFO",
			Body: &common.AnyValue{Value: &common.AnyValue_StringValue{StringValue: string(r.Data)}},
			Attributes: []*common.KeyValue{
				intAttr(AttrSeq, r.Seq), intAttr(AttrIndex, r.Index), strAttr(AttrAction, r.Action), strAttr(AttrResult, r.Result),
			},
		})
	}
	req := &collogs.ExportLogsServiceRequest{ResourceLogs: []*logs.ResourceLogs{{
		Resource:  e.res,
		ScopeLogs: []*logs.ScopeLogs{{Scope: &common.InstrumentationScope{Name: scopeName}, LogRecords: lrs}},
	}}}
	resp, err := e.client.Export(ctx, req)
	if err != nil {
		return fmt.Errorf("audit export: %w", err)
	}
	if p := resp.GetPartialSuccess(); p != nil && (p.GetRejectedLogRecords() != 0 || p.GetErrorMessage() != "") {
		return fmt.Errorf("audit export: the sink rejected %d of %d records: %s", p.GetRejectedLogRecords(), len(recs), p.GetErrorMessage())
	}
	return nil
}

// Close closes the connection.
func (e *Exporter) Close() error { return e.conn.Close() }

// intAttr is an integer attribute.
func intAttr(k string, v uint64) *common.KeyValue {
	return &common.KeyValue{Key: k, Value: &common.AnyValue{Value: &common.AnyValue_IntValue{IntValue: int64(v)}}} //nolint:gosec // G115: sequence numbers and indexes stay below 2^63.
}

// strAttr is a string attribute.
func strAttr(k, v string) *common.KeyValue {
	return &common.KeyValue{Key: k, Value: &common.AnyValue{Value: &common.AnyValue_StringValue{StringValue: v}}}
}
