package httpserver

import (
	"net/http"

	"github.com/go-chi/chi/v5"
)

// mountSeriesMaterialRoutes mounts the photos and the video links of a tour
// (event_series, migration 0255). Reads need event.read, writes event.update
// (tours have no permission of their own); the handlers check the tour
// against the path organization.
func (s *Server) mountSeriesMaterialRoutes(r chi.Router) {
	if !s.authEnabled() || s.eventQueries == nil {
		return
	}
	r.Group(func(pr chi.Router) {
		s.applyAuth(pr, "event.read", "events")
		pr.Get("/organizations/{org_id}/series/{series_id}/photos", s.handleListSeriesPhotos)
		pr.Get("/organizations/{org_id}/series/{series_id}/videos", s.handleListSeriesVideos)
	})
	if s.pool == nil {
		return
	}
	r.Group(func(pr chi.Router) {
		s.applyAuth(pr, "event.update", "events")
		pr.Post("/organizations/{org_id}/series/{series_id}/photos", s.handleAddSeriesPhoto)
		pr.Put("/organizations/{org_id}/series/{series_id}/photos/order", s.handleReorderSeriesPhotos)
		pr.Patch("/organizations/{org_id}/series/{series_id}/photos/{item_id}", s.handleUpdateSeriesPhoto)
		pr.Delete("/organizations/{org_id}/series/{series_id}/photos/{item_id}", s.handleDeleteSeriesPhoto)
		pr.Post("/organizations/{org_id}/series/{series_id}/videos", s.handleAddSeriesVideo)
		pr.Put("/organizations/{org_id}/series/{series_id}/videos/order", s.handleReorderSeriesVideos)
		pr.Delete("/organizations/{org_id}/series/{series_id}/videos/{video_id}", s.handleDeleteSeriesVideo)
	})
}

func (s *Server) handleListSeriesPhotos(w http.ResponseWriter, r *http.Request) {
	s.catalogHandler().HandleListSeriesPhotos(w, r)
}

func (s *Server) handleAddSeriesPhoto(w http.ResponseWriter, r *http.Request) {
	s.catalogHandler().HandleAddSeriesPhoto(w, r)
}

func (s *Server) handleUpdateSeriesPhoto(w http.ResponseWriter, r *http.Request) {
	s.catalogHandler().HandleUpdateSeriesPhoto(w, r)
}

func (s *Server) handleDeleteSeriesPhoto(w http.ResponseWriter, r *http.Request) {
	s.catalogHandler().HandleDeleteSeriesPhoto(w, r)
}

func (s *Server) handleReorderSeriesPhotos(w http.ResponseWriter, r *http.Request) {
	s.catalogHandler().HandleReorderSeriesPhotos(w, r)
}

func (s *Server) handleListSeriesVideos(w http.ResponseWriter, r *http.Request) {
	s.catalogHandler().HandleListSeriesVideos(w, r)
}

func (s *Server) handleAddSeriesVideo(w http.ResponseWriter, r *http.Request) {
	s.catalogHandler().HandleAddSeriesVideo(w, r)
}

func (s *Server) handleDeleteSeriesVideo(w http.ResponseWriter, r *http.Request) {
	s.catalogHandler().HandleDeleteSeriesVideo(w, r)
}

func (s *Server) handleReorderSeriesVideos(w http.ResponseWriter, r *http.Request) {
	s.catalogHandler().HandleReorderSeriesVideos(w, r)
}
