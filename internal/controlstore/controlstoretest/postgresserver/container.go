// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgresserver

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/ravindu-rev/ruralz/internal/statestore/statestoretest/redisserver"
)

// containerTimeout bounds starting a container, the pull of its image
// included. It only ends a broken test.
const containerTimeout = 5 * time.Minute

// startContainer starts a server of a container kind.
func startContainer(tb testing.TB, k Kind, files *tlsFiles) (*Server, error) {
	ctx, cancel := context.WithTimeout(tb.Context(), containerTimeout)
	defer cancel()
	script := filepath.Join(tb.TempDir(), "ruralz.sh")
	if err := os.WriteFile(script, []byte(initScript(files)), 0o600); err != nil {
		return nil, err
	}
	a := Admin()
	ctr, err := tcpostgres.Run(ctx, k.Image(), testcontainers.WithLogger(redisserver.NewTestLog(tb)),
		tcpostgres.WithUsername(a.Name), tcpostgres.WithPassword(a.Password),
		tcpostgres.WithInitScripts(script), tcpostgres.BasicWaitStrategies())
	if ctr != nil {
		tb.Cleanup(func() {
			if err := testcontainers.TerminateContainer(ctr); err != nil {
				tb.Errorf("postgresserver: %v", err)
			}
		})
	}
	if err != nil {
		return nil, err
	}
	addr, err := ctr.PortEndpoint(ctx, "5432/tcp", "")
	if err != nil {
		return nil, err
	}
	if files != nil {
		_, port, _ := strings.Cut(addr, ":")
		addr = localhost + ":" + port
	}
	return &Server{tb: tb, kind: k, addr: addr, tls: files, name: string(k)}, nil
}

// initScript returns what the image runs on a new data directory, before its
// server takes connections from outside.
func initScript(files *tlsFiles) string {
	var b strings.Builder
	file := func(redirect, name, content string) {
		fmt.Fprintf(&b, "cat %s\"$PGDATA/%s\" <<'EOF'\n%s\nEOF\n", redirect, name, strings.TrimRight(content, "\n"))
	}
	b.WriteString("#!/bin/sh\nset -eu\numask 077\n")
	fmt.Fprintf(&b, "psql -v ON_ERROR_STOP=1 --username \"$POSTGRES_USER\" --dbname \"$POSTGRES_DB\" <<'EOF'\n%s;\nEOF\n", strings.Join(statements(), ";\n"))
	file(">", "pg_hba.conf", accessRules(files != nil))
	if files != nil {
		file(">", "server.crt", string(files.leaf.ChainPEM))
		file(">", "server.key", string(files.leaf.KeyPEM))
		file(">>", "postgresql.conf", "ssl = on\nssl_cert_file = 'server.crt'\nssl_key_file = 'server.key'")
	}
	return b.String()
}
