package httpserver

// mount_scanner_ws.go — the hint hub of the scanner app (spec 69 section 5.3,
// MA-16), one per process. It starts its LISTEN connection and its journal
// poller lazily, on the first socket, so a server that never serves a socket
// (most tests) never holds a connection or polls; Shutdown closes them with
// the sockets.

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
	direct := ""
	if s.cfg != nil {
		direct = s.cfg.ScannerListenDatabaseURL
	}
	s.scannerHub = scannerapp.NewHub(scannerapp.HubOptions{
		// A connection of its own, outside the pool: LISTEN holds it for the
		// life of the process. SCANNER_LISTEN_DATABASE_URL names a direct
		// connection when DATABASE_URL goes through a transaction-mode
		// pooler, which would silently drop the LISTEN.
		Connect: func(ctx context.Context) (*pgx.Conn, error) {
			if direct != "" {
				return pgx.Connect(ctx, direct)
			}
			return pgx.ConnectConfig(ctx, pool.Config().ConnConfig.Copy())
		},
		Journal: pool,
		Logger:  s.logger,
	})
	return s.scannerHub
}

// closeScannerHub closes every hint socket, the LISTEN connection and the
// journal poller.
func (s *Server) closeScannerHub() {
	if s.scannerHub != nil {
		s.scannerHub.Close()
	}
}
