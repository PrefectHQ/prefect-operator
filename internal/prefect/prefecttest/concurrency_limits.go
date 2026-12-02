package prefecttest

import (
	"net/http"
)

// AddConcurrencyLimit creates a global concurrency limit and returns its ID.
func (s *Server) AddConcurrencyLimit(name string, limit int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	created := object{
		"id":                    newID(),
		"created":               now(),
		"name":                  name,
		"limit":                 limit,
		"active":                true,
		"active_slots":          0,
		"slot_decay_per_second": 0.0,
	}
	s.concurrencyLimits[created["id"].(string)] = created
	return created["id"].(string)
}

// findConcurrencyLimit returns the limit with the ID or name idOrName.
func (s *Server) findConcurrencyLimit(idOrName string) object {
	if limit, ok := s.concurrencyLimits[idOrName]; ok {
		return limit
	}
	for _, limit := range s.concurrencyLimits {
		if limit["name"] == idOrName {
			return limit
		}
	}
	return nil
}

func (s *Server) readConcurrencyLimit(w http.ResponseWriter, r *http.Request) {
	limit := s.findConcurrencyLimit(r.PathValue("id_or_name"))
	if limit == nil {
		writeError(w, http.StatusNotFound, "Concurrency Limit not found")
		return
	}
	writeJSON(w, http.StatusOK, limit)
}

// deleteConcurrencyLimit deletes a limit and detaches it from the deployments
// it is attached to, as Prefect's foreign key does with ON DELETE SET NULL.
func (s *Server) deleteConcurrencyLimit(w http.ResponseWriter, r *http.Request) {
	limit := s.findConcurrencyLimit(r.PathValue("id_or_name"))
	if limit == nil {
		writeError(w, http.StatusNotFound, "Concurrency Limit not found")
		return
	}
	id := limit["id"].(string)
	delete(s.concurrencyLimits, id)
	for _, deployment := range s.deployments {
		if attached, ok := deployment["global_concurrency_limit"].(object); ok && attached["id"] == id {
			deployment["global_concurrency_limit"] = nil
		}
	}
	w.WriteHeader(http.StatusNoContent)
}
