package control

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
)

// PIBASE attaches its realtime trigger to a table with realtime.enable_table(). A
// project's admin role is deliberately not allowed to execute realtime.notify_change()
// itself, so pg_restore (which runs as that admin) cannot replay the archive's
// CREATE TRIGGER entries for it: the first one fails with "permission denied for
// function realtime.notify_change" and the whole restore is lost. Restores therefore
// leave those entries out of the archive list and re-enable the tables afterwards
// through the supported helper, which grants no new privilege.

var (
	realtimeTableName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	// A live archive entry starts with its numeric id and a semicolon; a commented-out one starts with ";".
	tocEntryID = regexp.MustCompile(`^[0-9]+;$`)
)

// RealtimeTriggerTable reports the public table that a pg_restore list line attaches
// PIBASE's realtime trigger to. A line it cannot read with certainty (unusual table
// names, a different layout) is left alone, so a restore fails loudly instead of
// silently dropping live updates.
func RealtimeTriggerTable(line string) (string, bool) {
	fields := strings.Fields(line)
	// "3916; 2620 38377 TRIGGER public jobs pibase_realtime_change p_x_admin"
	if len(fields) != 8 || !tocEntryID.MatchString(fields[0]) || fields[3] != "TRIGGER" ||
		fields[4] != "public" || fields[6] != "pibase_realtime_change" || !realtimeTableName.MatchString(fields[5]) {
		return "", false
	}
	return fields[5], true
}

// StripRealtimeTriggers removes the realtime trigger entries from a pg_restore list
// file in place and returns the tables they belonged to, in archive order.
func StripRealtimeTriggers(listPath string) ([]string, error) {
	data, err := os.ReadFile(listPath)
	if err != nil {
		return nil, err
	}
	var keep, tables []string
	seen := map[string]bool{}
	for _, line := range strings.Split(string(data), "\n") {
		if table, ok := RealtimeTriggerTable(line); ok {
			if !seen[table] {
				seen[table] = true
				tables = append(tables, table)
			}
			continue
		}
		keep = append(keep, line)
	}
	if err := os.WriteFile(listPath, []byte(strings.Join(keep, "\n")), 0o600); err != nil {
		return nil, err
	}
	return tables, nil
}

// EnableRealtimeTables re-enables realtime on the given public tables as the project's
// admin role, using realtime.enable_table(). projectURL must connect to the project's
// database as a role that may become that admin (the import login, or the operator).
func EnableRealtimeTables(ctx context.Context, projectURL, admin string, tables []string) error {
	if len(tables) == 0 {
		return nil
	}
	conn, err := pgx.Connect(ctx, projectURL)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	if _, err = conn.Exec(ctx, `SET ROLE `+pgx.Identifier{admin}.Sanitize()); err != nil {
		return err
	}
	for _, table := range tables {
		if _, err = conn.Exec(ctx, `SELECT realtime.enable_table($1::text::regclass)`, "public."+pgx.Identifier{table}.Sanitize()); err != nil {
			return fmt.Errorf("enable realtime for %s: %w", table, err)
		}
	}
	return nil
}
