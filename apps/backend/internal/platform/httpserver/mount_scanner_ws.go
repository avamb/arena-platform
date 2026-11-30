package httpserver

// mount_scanner_ws.go — the hint hub of the scanner app (spec 69 section 5.3,
// MA-16), one per process. It opens its LISTEN connection lazily, on the
// first socket, so a server that never serves a socket (most tests) never
// holds one; Shutdown closes it with the sockets.

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/scannerapp"
)

// newScannerHub builds the hint hub, nil without a database.
func (s *Server) newScannerHub() *scannerapp.Hub {
	if s.pgxPool == nil {
		return nil
	}
	if s.scannerHub != nil {
		return s.scannerHub
	}
	pool := s.pgxPool
	s.scannerHub = scannerapp.NewHub(scannerapp.HubOptions{
		// A connection of its own, outside the pool: LISTEN holds it for the
		// life of the process.
		Connect: func(ctx context.Context) (*pgx.Conn, error) {
			return pgx.ConnectConfig(ctx, pool.Config().ConnConfig.Copy())
		},
		Logger: s.logger,
	})
	return s.scannerHub
}

// closeScannerHub closes every hint socket and the LISTEN connection.
func (s *Server) closeScannerHub() {
	if s.scannerHub != nil {
		s.scannerHub.Close()
	}
}
