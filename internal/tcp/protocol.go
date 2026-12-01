// Copyright 2016-2023 ClickHouse, Inc.
// SPDX-License-Identifier: Apache-2.0
//
// Modified from github.com/ClickHouse/ch-go at d9ee203084e4e630b10e8fc2af1a6203e7be69ab,
// proto/client_hello.go and proto/server_hello.go. Uses bounded wire I/O and
// negotiates the revision before decoding optional fields.
// JWT handling also draws on github.com/ClickHouse/clickhouse-go at
// 8d1e509ce57219472232d909ea16176470ea36b1, jwt.go:7-16 and conn.go:88-97,
// adding static tokens and rejecting empty tokens.
// Full licenses: ../../LICENSES/ch-go-Apache-2.0.txt and ../../LICENSES/clickhouse-go-Apache-2.0.txt.

// Package tcp implements the ClickHouse Native TCP transport.
package tcp

import (
	"context"
	"errors"
	"fmt"

	"github.com/MunMunMiao/go-ckom/internal/wire"
)

const (
	MinRevision    = 54459
	ClientRevision = 54460

	FeatureTimezone                  = 54058
	FeatureQuotaKeyInClientInfo      = 54060
	FeatureDisplayName               = 54372
	FeatureVersionPatch              = 54401
	FeatureOpenTelemetry             = 54442
	FeatureDistributedDepth          = 54448
	FeatureQueryStartTime            = 54449
	FeatureParallelReplicas          = 54453
	FeatureAddendum                  = 54458
	FeatureParameters                = 54459
	FeatureServerQueryTimeInProgress = 54460
)

const (
	ClientCodeHello  = 0
	ClientCodeQuery  = 1
	ClientCodeData   = 2
	ClientCodeCancel = 3
	ClientCodePing   = 4

	ServerCodeHello         = 0
	ServerCodeData          = 1
	ServerCodeException     = 2
	ServerCodeProgress      = 3
	ServerCodePong          = 4
	ServerCodeEndOfStream   = 5
	ServerCodeProfileInfo   = 6
	ServerCodeTotals        = 7
	ServerCodeExtremes      = 8
	ServerCodeLog           = 10
	ServerCodeTableColumns  = 11
	ServerCodeProfileEvents = 14

	StageComplete = 2
)

const jwtAuthMarker = " JWT AUTHENTICATION "

type ServerHello struct {
	Name, Timezone, DisplayName string
	Major, Minor, Patch         uint64
	Revision, EffectiveRevision uint64
}

func (c *Conn) handshake(ctx context.Context, cfg Config) error {
	username, password := cfg.Username, cfg.Password
	if cfg.GetJWT != nil || cfg.JWT != "" {
		username, password = jwtAuthMarker, cfg.JWT
		if cfg.GetJWT != nil {
			token, err := cfg.GetJWT(ctx)
			if err != nil {
				return fmt.Errorf("tcp: get JWT: %w", err)
			}
			password = token
		}
		if password == "" {
			return errors.New("tcp: empty JWT")
		}
	}

	w := wire.NewWriter(c.raw)
	w.WriteUVarInt(ClientCodeHello)
	w.WriteString(cfg.ClientName)
	w.WriteUVarInt(cfg.Major)
	w.WriteUVarInt(cfg.Minor)
	w.WriteUVarInt(ClientRevision)
	w.WriteString(cfg.Database)
	w.WriteString(username)
	w.WriteString(password)
	if err := w.Flush(); err != nil {
		return fmt.Errorf("tcp: send Hello: %w", err)
	}
	server, err := readHello(c.r)
	if err != nil {
		return fmt.Errorf("tcp: receive Hello: %w", err)
	}
	c.server = server
	if server.EffectiveRevision >= FeatureAddendum {
		w.WriteString(cfg.QuotaKey)
		if err := w.Flush(); err != nil {
			return fmt.Errorf("tcp: send Addendum: %w", err)
		}
	}
	return nil
}

func readHello(r *wire.Reader) (ServerHello, error) {
	code, err := r.ReadUVarInt()
	if err != nil {
		return ServerHello{}, err
	}
	switch code {
	case ServerCodeException:
		return ServerHello{}, readException(r)
	case ServerCodeHello:
	default:
		return ServerHello{}, unexpectedPacket("Hello", code)
	}

	s := ServerHello{
		Name:     readField(&err, r.ReadString),
		Major:    readField(&err, r.ReadUVarInt),
		Minor:    readField(&err, r.ReadUVarInt),
		Revision: readField(&err, r.ReadUVarInt),
	}
	if err != nil {
		return s, err
	}
	if s.Revision < MinRevision {
		return s, fmt.Errorf("unsupported server revision %d (minimum %d)", s.Revision, MinRevision)
	}
	v := min(ClientRevision, s.Revision)
	s.EffectiveRevision = v
	if v >= FeatureTimezone {
		s.Timezone = readField(&err, r.ReadString)
	}
	if v >= FeatureDisplayName {
		s.DisplayName = readField(&err, r.ReadString)
	}
	if v >= FeatureVersionPatch {
		s.Patch = readField(&err, r.ReadUVarInt)
	}
	return s, err
}

// readField stops a packet decoder at the first failed field.
func readField[T any](err *error, read func() (T, error)) (v T) {
	if *err == nil {
		v, *err = read()
	}
	return v
}

func unexpectedPacket(state string, code uint64) error {
	return fmt.Errorf("tcp: unexpected server packet %d while awaiting %s", code, state)
}
