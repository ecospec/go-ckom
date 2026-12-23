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

type TraceContext struct {
	TraceID    [16]byte
	SpanID     [8]byte
	TraceState string
	TraceFlags byte
}

func (t TraceContext) validIDs() bool { return t.TraceID != [16]byte{} && t.SpanID != [8]byte{} }

func validTraceKeyPart(s string, maxLen int, digitStart bool) bool {
	if len(s) == 0 || len(s) > maxLen {
		return false
	}
	for i := range len(s) {
		c := s[i]
		isLow, isDig := c >= 'a' && c <= 'z', c >= '0' && c <= '9'
		if i == 0 && !isLow && (!digitStart || !isDig) {
			return false
		}
		if !isLow && !isDig && c != '_' && c != '*' && c != '/' && c != '-' {
			return false
		}
	}
	return true
}

func validateTraceState(state string) error {
	if state == "" {
		return nil
	}
	if len(state) > 512 {
		return errors.New("tcp: W3C tracestate exceeds limits")
	}
	seen, members := make(map[string]bool), 0
	for member := range strings.SplitSeq(state, ",") {
		if members++; members > 32 {
			return errors.New("tcp: W3C tracestate exceeds limits")
		}
		if member = strings.Trim(member, " \t"); member == "" {
			continue
		}
		key, value, ok := strings.Cut(member, "=")
		key, value = strings.TrimRight(key, " \t"), strings.TrimLeft(value, " \t")
		var validKey bool
		if tenant, sys, hasAt := strings.Cut(key, "@"); hasAt {
			validKey = validTraceKeyPart(tenant, 241, true) && validTraceKeyPart(sys, 14, false)
		} else {
			validKey = validTraceKeyPart(key, 256, false)
		}
		if !ok || !validKey || seen[key] || len(value) == 0 || len(value) > 256 ||
			strings.IndexFunc(value, func(r rune) bool { return r < ' ' || r > '~' || r == '=' }) >= 0 {
			return errors.New("tcp: invalid W3C tracestate")
		}
		seen[key] = true
	}
	return nil
}

type ClientInfo struct {
	InitialQueryID, InitialAddress, ClientHostname, ClientName, QuotaKey string
	InitialTime                                                          int64
	Trace                                                                TraceContext
}

func (c ClientInfo) encode(w *wire.Writer, revision uint64) {
	_ = w.WriteUInt8(1)
	_ = w.WriteString("")
	_ = w.WriteString(c.InitialQueryID)
	_ = w.WriteString(c.InitialAddress)
	_ = w.WriteInt64(c.InitialTime)
	_ = w.WriteUInt8(1)
	_ = w.WriteString("")
	_ = w.WriteString(c.ClientHostname)
	_ = w.WriteString(c.ClientName)
	_ = w.WriteUVarInt(0)
	_ = w.WriteUVarInt(0)
	_ = w.WriteUVarInt(revision)
	_ = w.WriteString(c.QuotaKey)
	_ = w.WriteUVarInt(0)
	_ = w.WriteUVarInt(0)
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
	_ = w.WriteUVarInt(0)
	_ = w.WriteUVarInt(0)
	_ = w.WriteUVarInt(0)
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
	SQL, QueryID   string
	Info           ClientInfo
	Settings       []Setting
	Params         map[string]Param
	ExternalTables []ExternalTable
	Roles          []string
	HasRoles       bool
	Handlers
}

func (c *Client) writeQuery(w *wire.Writer, conn *Conn, req QueryRequest) error {
	sql, err := sqllex.ValidateSingleStatement(req.SQL)
	if err != nil {
		return err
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
	if info.InitialAddress == "" && conn.raw != nil && conn.raw.LocalAddr() != nil {
		info.InitialAddress = conn.raw.LocalAddr().String()
	}
	info.InitialTime, info.ClientHostname = cmp.Or(info.InitialTime, time.Now().UnixMicro()), cmp.Or(info.ClientHostname, c.hostname)
	info.ClientName, info.QuotaKey = c.cfg.ClientName, cmp.Or(info.QuotaKey, c.cfg.QuotaKey)

	_ = w.WriteUVarInt(ClientCodeQuery)
	_ = w.WriteString(id)
	info.encode(w, conn.server.EffectiveRevision)
	for _, s := range req.Settings {
		if s.Name == "" || s.Flags & ^uint64(SettingImportant|SettingCustom|SettingObsolete) != 0 {
			return errors.New("tcp: invalid setting name or flags")
		}
		_ = w.WriteString(s.Name)
		_ = w.WriteUVarInt(s.Flags)
		_ = w.WriteString(s.Value)
	}
	if srv := conn.server; (srv.Major > 26 || srv.Major == 26 && srv.Minor >= 8) && sqllex.ClassifyOperation(sql) == "INSERT" &&
		!slices.ContainsFunc(req.Settings, func(s Setting) bool {
			return strings.EqualFold(s.Name, "input_format_read_datetime_number_as_raw_value")
		}) {
		_ = w.WriteString("input_format_read_datetime_number_as_raw_value")
		_ = w.WriteUVarInt(0)
		_ = w.WriteString("1")
	}
	_ = w.WriteString("")
	_ = w.WriteString("")
	_ = w.WriteUVarInt(StageComplete)
	var comp uint64
	if conn.fw != nil {
		comp = 1
	}
	_ = w.WriteUVarInt(comp)
	_ = w.WriteString(sql)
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
	for _, table := range req.ExternalTables {
		if table.Name == "" || table.Block == nil || len(table.Block.Columns) == 0 {
			return errors.New("tcp: external table requires a name and schema")
		}
	}
	return w.Err()
}
