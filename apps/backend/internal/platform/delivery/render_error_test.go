package delivery

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/delivery/pdf"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/delivery/templates"
)

// stubRenderer replaces the ticket renderer for one test.
func stubRenderer(t *testing.T, f func(context.Context, pdf.Ticket) ([]byte, error)) {
	t.Helper()
	old := renderPDF
	renderPDF = f
	t.Cleanup(func() { renderPDF = old })
}

func TestRenderTicketPDF_FailuresAreErrors(t *testing.T) {
	render := func() ([]byte, error) {
		return renderTicketPDF(context.Background(), nil, uuid.New(), Payload{}, templates.Branding{}, []byte("logo"), nil)
	}
	stubRenderer(t, func(context.Context, pdf.Ticket) ([]byte, error) { return nil, errors.New("boom") })
	if out, err := render(); err == nil || out != nil {
		t.Errorf("render error: out=%d bytes, err=%v", len(out), err)
	}
	renderPDF = func(context.Context, pdf.Ticket) ([]byte, error) { panic("boom") }
	if out, err := render(); err == nil || out != nil {
		t.Errorf("panic: out=%d bytes, err=%v", len(out), err)
	}
	renderPDF = func(_ context.Context, tk pdf.Ticket) ([]byte, error) {
		if tk.OrgLogo != nil {
			panic("bad picture")
		}
		return []byte("%PDF without pictures"), nil
	}
	if out, err := render(); err != nil || string(out) != "%PDF without pictures" {
		t.Errorf("second try without pictures: %q, %v", out, err)
	}
}

func TestRenderOrder_PanicIsAnError(t *testing.T) {
	old := renderManyPDF
	t.Cleanup(func() { renderManyPDF = old })
	renderManyPDF = func(context.Context, []pdf.Ticket) ([]byte, error) { panic("boom") }
	if _, err := renderManyRecovered(context.Background(), nil); err == nil {
		t.Error("want an error")
	}
}

func TestTicketPDFBytes_NoStoreReturnsTheRenderError(t *testing.T) {
	stubRenderer(t, func(context.Context, pdf.Ticket) ([]byte, error) { return nil, errors.New("boom") })
	_, err := ticketPDFBytes(context.Background(), HandlerOptions{}, testDiscardLogger(), uuid.New(), Payload{}, templates.Branding{}, nil)
	if err == nil {
		t.Error("want an error, not a letter without its PDF")
	}
}

func testDiscardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestIsBareSheet_KnowsTheTextSheets(t *testing.T) {
	for text, want := range map[string]bool{
		"<< /Type /Font /BaseFont /Helvetica >>": true, "(Concert) Tj": false,
	} {
		if got := isBareSheet(base64.StdEncoding.EncodeToString([]byte(text))); got != want {
			t.Errorf("isBareSheet(%q) = %v", text, got)
		}
	}
}
