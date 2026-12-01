//go:build e2e

package e2e_test

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/MunMunMiao/go-ckom"
)

func TestAuthSecurityInvalidCredentials(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, good *ckom.Client) {
		if err := checkConnection(t.Context(), good); err != nil {
			t.Fatal(err)
		}
		cfg := baseConfig(protocol, os.Getenv("CKOM_E2E_DATABASE"))
		sentinel := uniqueTempName("invalid_password")
		cfg.Auth.Username, cfg.Auth.Password = uniqueTempName("invalid_user"), sentinel
		bad := openClient(t, cfg)
		queryID := uniqueTempName("invalid_auth")
		err := bad.Exec(t.Context(), "SELECT 1", ckom.WithQueryID(queryID))
		e, ok := errors.AsType[*ckom.Error](err)
		if !ok {
			t.Fatalf("authentication error has type %T", err)
		}

		checkText := func(field, value string) {
			t.Helper()
			if strings.Contains(value, sentinel) {
				t.Errorf("invalid password leaked through %s", field)
			}
		}
		checkText("Error()", err.Error())
		checkText("structured error", fmt.Sprintf("%+v", *e))
		for cause := e.Cause; cause != nil; cause = errors.Unwrap(cause) {
			checkText("cause", cause.Error())
			checkText("structured cause", fmt.Sprintf("%#v", cause))
		}
		var checkException func(*ckom.ServerException)
		checkException = func(exception *ckom.ServerException) {
			if exception == nil {
				return
			}
			checkText("exception", fmt.Sprintf("%+v", *exception))
			for _, nested := range exception.Nested {
				checkException(nested)
			}
		}
		checkException(e.Exception)

		if e.Kind != ckom.ErrorKindRequestFailed || e.ExecutionState != ckom.ExecutionStateRejected ||
			e.QueryID != queryID || e.ClickHouseCode != 516 || e.ClickHouseName != "AUTHENTICATION_FAILED" {
			t.Errorf("wrong authentication classification: kind=%s state=%s query_id_matches=%t code=%d",
				e.Kind, e.ExecutionState, e.QueryID == queryID, e.ClickHouseCode)
		}
		wantStatus := 0
		if protocol == ckom.ProtocolHTTP {
			wantStatus = http.StatusForbidden
			if e.ResponseText != "" || e.Cause != nil {
				t.Error("HTTP auth rejection retained response diagnostics")
			}
		}
		if e.HTTPStatus != wantStatus {
			t.Errorf("HTTP status = %d, want %d", e.HTTPStatus, wantStatus)
		}
		classification := ckom.ClassifyError(err)
		if classification.ErrorType != "AUTHENTICATION_FAILED" || classification.StatusCode != "516" {
			t.Error("authentication failure has incorrect safe classification")
		}
	})
}

func TestAuthSecurityHTTPPasswordChallenge(t *testing.T) {
	requireE2E(t)
	cfg := baseConfig(ckom.ProtocolHTTP, os.Getenv("CKOM_E2E_DATABASE"))
	sentinel := uniqueTempName("invalid_default_password")
	cfg.Auth = ckom.Auth{Username: "default", Password: sentinel}
	client := openClient(t, cfg)
	err := client.Exec(t.Context(), "SELECT 1")
	if err == nil {
		t.Skip("this ClickHouse endpoint permits passwordless access for the default user")
	}
	e, ok := errors.AsType[*ckom.Error](err)
	if !ok || e.Kind != ckom.ErrorKindRequestFailed || e.ExecutionState != ckom.ExecutionStateRejected ||
		e.ResponseText != "" || e.Cause != nil {
		t.Fatalf("default-user authentication did not produce a redacted error (error=%v, type=%T)", err, err)
	}
	isChallenge := e.HTTPStatus == http.StatusUnauthorized && e.ClickHouseCode == 194 && e.ClickHouseName == "REQUIRED_PASSWORD"
	isRejected := e.HTTPStatus == http.StatusForbidden && e.ClickHouseCode == 516 && e.ClickHouseName == "AUTHENTICATION_FAILED"
	if !isChallenge && !isRejected {
		t.Fatalf("unexpected default-user HTTP error: status=%d code=%d name=%q", e.HTTPStatus, e.ClickHouseCode, e.ClickHouseName)
	}
	if strings.Contains(err.Error()+e.Message, sentinel) {
		t.Error("invalid password leaked through the HTTP auth diagnostic")
	}
	got := ckom.ClassifyError(err)
	if isChallenge && (got.ErrorType != "REQUIRED_PASSWORD" || got.StatusCode != "194") ||
		isRejected && (got.ErrorType != "AUTHENTICATION_FAILED" || got.StatusCode != "516") {
		t.Errorf("password challenge classification = %+v", got)
	}
}
