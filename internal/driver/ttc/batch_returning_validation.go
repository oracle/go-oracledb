/*
** Copyright (c) 2026 Oracle and/or its affiliates.
** The Universal Permissive License (UPL), Version 1.0
 */

package ttc

import (
	"fmt"
	"strings"
	"unicode"

	"github.com/oracle/go-oracledb/v26/internal/common"
	driverCommon "github.com/oracle/go-oracledb/v26/internal/driver/common"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

// validateBatchReturning checks that RETURNING declarations correspond to the
// actual output placeholders, rather than assuming that trailing binds are OUT.
func validateBatchReturning(query string, binds *bindDetails, batch *driverCommon.Batch) error {
	outputs, found, err := returningOutputBinds(query)
	if err != nil {
		return common.NewOracleError(oracleErrors.InvalidSqlOutParameter, err)
	}
	if !found && len(batch.Returning) == 0 {
		return nil
	}
	if !found || len(outputs) != len(batch.Returning) {
		return common.NewOracleError(oracleErrors.InvalidSqlOutParameter, fmt.Errorf("RETURNING output bind count does not match declarations"))
	}
	// An output name must occur once and must not be reused by an input bind.
	// The existing batch planner maps each unique bind name to one position.
	if len(outputs) > len(binds.bindNames) {
		return common.NewOracleError(oracleErrors.InvalidSqlOutParameter, nil)
	}
	start := len(binds.bindNames) - len(outputs)
	for i, name := range outputs {
		if binds.bindNames[start+i] != name || len(binds.bindMap[name]) != 1 {
			return common.NewOracleError(oracleErrors.InvalidSqlOutParameter, fmt.Errorf("RETURNING output binds must be distinct and separate from input binds"))
		}
	}
	return nil
}

// returningOutputBinds scans top-level SQL tokens, ignoring quoted text and
// comments. Only a comma-separated list of bind placeholders is accepted after
// RETURNING INTO; Oracle remains responsible for validating the SQL itself.
func returningOutputBinds(query string) ([]string, bool, error) {
	runes := []rune(query)
	depth, returning, into := 0, false, false
	outputs := []string{}
	wantBind := true
	for i := 0; i < len(runes); {
		if end, skipped := skipCommentOrString(runes, i); skipped {
			if into && runes[i] != '-' && runes[i] != '/' {
				return nil, true, fmt.Errorf("expected RETURNING output bind")
			}
			i = end
			continue
		}
		ch := runes[i]
		if unicode.IsSpace(ch) {
			i++
			continue
		}
		if into {
			if ch == ';' && !wantBind {
				i++
				for i < len(runes) {
					if unicode.IsSpace(runes[i]) {
						i++
						continue
					}
					if end, skipped := skipCommentOrString(runes, i); skipped && (runes[i] == '-' || runes[i] == '/') {
						i = end
						continue
					}
					return nil, true, fmt.Errorf("unexpected text after RETURNING")
				}
				break
			}
			if ch == ',' && !wantBind {
				wantBind = true
				i++
				continue
			}
			if ch != ':' || !wantBind {
				return nil, true, fmt.Errorf("expected RETURNING output bind")
			}
			start := i + 1
			i = start
			for i < len(runes) && (unicode.IsLetter(runes[i]) || unicode.IsDigit(runes[i]) || runes[i] == '_' || runes[i] == '$' || runes[i] == '#' || runes[i] == '@') {
				i++
			}
			if i == start {
				return nil, true, fmt.Errorf("empty RETURNING output bind")
			}
			outputs = append(outputs, string(runes[start:i]))
			wantBind = false
			continue
		}
		if ch == '(' {
			depth++
			i++
			continue
		}
		if ch == ')' {
			if depth > 0 {
				depth--
			}
			i++
			continue
		}
		if ch == ':' {
			i++
			for i < len(runes) && (unicode.IsLetter(runes[i]) || unicode.IsDigit(runes[i]) || runes[i] == '_' || runes[i] == '$' || runes[i] == '#' || runes[i] == '@') {
				i++
			}
			continue
		}
		if unicode.IsLetter(ch) || ch == '_' {
			start := i
			i++
			for i < len(runes) && (unicode.IsLetter(runes[i]) || unicode.IsDigit(runes[i]) || runes[i] == '_' || runes[i] == '$' || runes[i] == '#') {
				i++
			}
			if depth == 0 {
				word := strings.ToUpper(string(runes[start:i]))
				if returning && word == "INTO" {
					into = true
				} else if word == "RETURNING" || word == "RETURN" {
					returning = true
				}
			}
			continue
		}
		i++
	}
	if returning && (!into || wantBind) {
		return nil, true, fmt.Errorf("invalid RETURNING INTO clause")
	}
	return outputs, returning, nil
}
