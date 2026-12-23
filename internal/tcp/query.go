// Copyright 2016-2023 ClickHouse, Inc.
// SPDX-License-Identifier: Apache-2.0
//
// Modified from github.com/ClickHouse/ch-go at d9ee203084e4e630b10e8fc2af1a6203e7be69ab,
// proto/client_info.go and proto/query.go. Uses bounded wire I/O, stdlib trace
// IDs, and validated, typed parameters.
// Full license: ../../LICENSES/ch-go-Apache-2.0.txt.

package tcp

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/nativeblock"
	"github.com/ecospec/go-ckom/internal/sqllex"
	"github.com/ecospec/go-ckom/internal/wire"
)

type ClientInfo struct {
	InitialUser, InitialQueryID, InitialAddress string
	InitialTime                                 int64 // Unix microseconds.
	OSUser, ClientHostname, ClientName          string
	Major, Minor, Patch                         uint64
	QuotaKey                                    string
	DistributedDepth                            uint64
	Trace                                       TraceContext
	CollaborateWithInitiator                    bool
	CountParticipatingReplicas                  uint64
	NumberOfCurrentReplica                      uint64
}

func (c ClientInfo) encode(w *wire.Writer, revision uint64) {
	_ = w.WriteUInt8(1) // Initial query.
	_ = w.WriteString(c.InitialUser)
	_ = w.WriteString(c.InitialQueryID)
	_ = w.WriteString(c.InitialAddress)
	if revision >= FeatureQueryStartTime {
		_ = w.WriteInt64(c.InitialTime)
	}
	_ = w.WriteUInt8(1) // TCP interface.
	_ = w.WriteString(c.OSUser)
	_ = w.WriteString(c.ClientHostname)
	_ = w.WriteString(c.ClientName)
	_ = w.WriteUVarInt(c.Major)
	_ = w.WriteUVarInt(c.Minor)
	_ = w.WriteUVarInt(revision)

	if revision >= FeatureQuotaKeyInClientInfo {
		_ = w.WriteString(c.QuotaKey)
	}
	if revision >= FeatureDistributedDepth {
		_ = w.WriteUVarInt(c.DistributedDepth)
	}
	if revision >= FeatureVersionPatch {
		_ = w.WriteUVarInt(c.Patch)
	}
	if revision >= FeatureOpenTelemetry {
		hasTrace := c.Trace.validIDs()
		_ = w.WriteBool(hasTrace)
		if hasTrace {
			slices.Reverse(c.Trace.TraceID[:8])
			slices.Reverse(c.Trace.TraceID[8:])
			slices.Reverse(c.Trace.SpanID[:])
			_ = w.WriteRaw(c.Trace.TraceID[:])
			_ = w.WriteRaw(c.Trace.SpanID[:])
			_ = w.WriteString(c.Trace.TraceState)
			_ = w.WriteUInt8(c.Trace.TraceFlags)
		}
	}
	if revision >= FeatureParallelReplicas {
		var collaborate uint64
		if c.CollaborateWithInitiator {
			collaborate = 1
		}
		_ = w.WriteUVarInt(collaborate)
		_ = w.WriteUVarInt(c.CountParticipatingReplicas)
		_ = w.WriteUVarInt(c.NumberOfCurrentReplica)
	}
}

const (
	SettingImportant = 0x01
	SettingCustom    = 0x02
	SettingObsolete  = 0x04
)

type Setting struct {
	Name, Value string
	Flags       uint64
}

type Param struct {
	Type  chtype.TypeDesc
	Value any
}

type ExternalTable struct {
	Name  string
	Block *nativeblock.Block
}

type QueryRequest struct {
	SQL, QueryID, InterserverSecret string
	Body                            string
	Info                            ClientInfo
	Settings                        []Setting
	Params                          map[string]Param
	ExternalTables                  []ExternalTable
	Roles                           []string
	HasRoles                        bool // An explicit empty role list selects NONE.
	Handlers
}

func needsRawDateTimeTicks(server ServerHello, sql string, settings []Setting) bool {
	if server.Major <= 26 && (server.Major != 26 || server.Minor < 8) {
		return false
	}
	if sqllex.ClassifyOperation(sql) != "INSERT" {
		return false
	}
	return !slices.ContainsFunc(settings, func(s Setting) bool {
		return strings.EqualFold(s.Name, "input_format_read_datetime_number_as_raw_value")
	})
}

func (c *Client) writeQuery(w *wire.Writer, conn *Conn, req QueryRequest) error {
	sql, err := sqllex.ValidateSingleStatement(req.SQL)
	if err != nil {
		return err
	}
	if req.Body != "" {
		if strings.ContainsRune(req.Body, 0) {
			return errors.New("tcp: query body contains a NUL byte")
		}
		if !sqllex.HasLeadingWords(sql, "INSERT") {
			return errors.New("tcp: query body requires an INSERT statement")
		}
		sql += "\n" + req.Body
	}
	for _, role := range req.Roles {
		if !sqllex.ValidPlainText(role) || sqllex.ValidateIdentifier(role) != nil {
			return errors.New("tcp: invalid role name")
		}
	}
	id := req.QueryID
	if id == "" {
		id = uuid.NewV4().String()
	} else if err := sqllex.ValidateQueryID(id); err != nil {
		return err
	}
	info := req.Info
	if !sqllex.ValidPlainText(info.ClientName) || !sqllex.ValidPlainText(c.cfg.ClientName) ||
		!sqllex.ValidPlainText(info.QuotaKey) || !sqllex.ValidPlainText(c.cfg.QuotaKey) {
		return errors.New("tcp: invalid client name or quota key")
	}
	if info.Trace != (TraceContext{}) {
		if !info.Trace.validIDs() {
			return errors.New("tcp: invalid trace or span ID")
		}
		if err := validateTraceState(info.Trace.TraceState); err != nil {
			return err
		}
	}
	info.InitialQueryID = cmp.Or(info.InitialQueryID, id)
	if info.InitialAddress == "" && conn.raw.LocalAddr() != nil {
		info.InitialAddress = conn.raw.LocalAddr().String()
	}
	info.InitialTime = cmp.Or(info.InitialTime, time.Now().UnixMicro())
	info.OSUser = cmp.Or(info.OSUser, c.cfg.OSUser)
	info.ClientHostname = cmp.Or(info.ClientHostname, c.cfg.ClientHostname)
	info.ClientName = c.cfg.ClientName
	info.Major, info.Minor, info.Patch = c.cfg.Major, c.cfg.Minor, c.cfg.Patch
	info.QuotaKey = cmp.Or(info.QuotaKey, c.cfg.QuotaKey)
	v := conn.server.EffectiveRevision

	_ = w.WriteUVarInt(ClientCodeQuery)
	_ = w.WriteString(id)
	info.encode(w, v)
	for _, s := range req.Settings {
		if s.Name == "" || s.Flags & ^uint64(SettingImportant|SettingCustom|SettingObsolete) != 0 {
			return errors.New("tcp: invalid setting name or flags")
		}
		_ = w.WriteString(s.Name)
		_ = w.WriteUVarInt(s.Flags)
		_ = w.WriteString(s.Value)
	}
	if needsRawDateTimeTicks(conn.ServerInfo(), sql, req.Settings) {
		_ = w.WriteString("input_format_read_datetime_number_as_raw_value")
		_ = w.WriteUVarInt(0)
		_ = w.WriteString("1")
	}
	_ = w.WriteString("")
	_ = w.WriteString(req.InterserverSecret)
	_ = w.WriteUVarInt(StageComplete)
	if conn.fw == nil {
		_ = w.WriteUVarInt(0)
	} else {
		_ = w.WriteUVarInt(1)
	}
	_ = w.WriteString(sql)
	if v >= FeatureParameters {
		for _, name := range slices.Sorted(maps.Keys(req.Params)) {
			if err := sqllex.ValidateQueryParamKey(name); err != nil {
				return err
			}
			p := req.Params[name]
			value, err := chtype.FormatNativeParam(p.Type, p.Value)
			if err != nil {
				return fmt.Errorf("tcp: parameter %q: %w", name, err)
			}
			_ = w.WriteString(name)
			_ = w.WriteUVarInt(SettingCustom)
			_ = w.WriteString(value)
		}
		_ = w.WriteString("")
	}
	for _, table := range req.ExternalTables {
		if table.Name == "" || table.Block == nil || len(table.Block.Columns) == 0 {
			return errors.New("tcp: external table requires a name and schema")
		}
	}
	return w.Err()
}
