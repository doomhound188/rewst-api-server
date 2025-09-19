package handlers

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os/exec"
	"sync"
	"time"

	"rewst-api-server/internal/rewst"

	"github.com/google/uuid"
	"github.com/gorilla/mux"
)

// Handler contains the dependencies for HTTP handlers
type Handler struct {
	rewstClient *rewst.Client
	sessions    map[string]*Session
	mutex       sync.RWMutex
}

// Session represents a PowerShell session
type Session struct {
	ID     string
	Cmd    *exec.Cmd
	Stdin  io.WriteCloser
	Stdout io.ReadCloser
	Stderr io.ReadCloser
	Buffer string
	Done   chan bool
	mutex  sync.RWMutex
}

// New creates a new Handler instance
func New(rewstClient *rewst.Client) *Handler {
	handler := &Handler{
		rewstClient: rewstClient,
		sessions:    make(map[string]*Session),
	}

	// Start cleanup goroutine
	go handler.cleanupSessions()

	return handler
}

// cleanupSessions periodically removes inactive sessions
func (h *Handler) cleanupSessions() {
	ticker := time.NewTicker(10 * time.Minute)
	defer ticker.Stop()

	for range ticker.C {
		h.mutex.Lock()
		for id, session := range h.sessions {
			// Check if session is still active
			select {
			case <-session.Done:
				// Session is done, remove it
				delete(h.sessions, id)
				log.Printf("Cleaned up session %s", id)
			default:
				// Session is still active, leave it
			}
		}
		h.mutex.Unlock()
	}
}

// StartSession handles POST /api/sessions/start
func (h *Handler) StartSession(w http.ResponseWriter, r *http.Request) {
	sessionID := uuid.New().String()

	// Create PowerShell process
	cmd := exec.Command("powershell.exe", "-NoExit", "-Command", "-")

	// Get pipes
	stdin, err := cmd.StdinPipe()
	if err != nil {
		http.Error(w, fmt.Sprintf("Failed to create stdin pipe: %v", err), http.StatusInternalServerError)
		return
	}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		http.Error(w, fmt.Sprintf("Failed to create stdout pipe: %v", err), http.StatusInternalServerError)
		return
	}

	stderr, err := cmd.StderrPipe()
	if err != nil {
		http.Error(w, fmt.Sprintf("Failed to create stderr pipe: %v", err), http.StatusInternalServerError)
		return
	}

	// Start the process
	if err := cmd.Start(); err != nil {
		http.Error(w, fmt.Sprintf("Failed to start PowerShell: %v", err), http.StatusInternalServerError)
		return
	}

	// Create session
	session := &Session{
		ID:     sessionID,
		Cmd:    cmd,
		Stdin:  stdin,
		Stdout: stdout,
		Stderr: stderr,
		Buffer: "",
		Done:   make(chan bool, 1),
	}

	// Store session
	h.mutex.Lock()
	h.sessions[sessionID] = session
	h.mutex.Unlock()

	// Start goroutines for handling I/O
	go h.handleStdout(session)
	go h.handleStderr(session)
	go h.handleProcess(session)

	// Return session ID
	response := map[string]string{
		"sessionId": sessionID,
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

// handleStdout handles reading from the PowerShell process stdout
func (h *Handler) handleStdout(session *Session) {
	scanner := bufio.NewScanner(session.Stdout)
	for scanner.Scan() {
		output := scanner.Text()
		session.mutex.Lock()
		session.Buffer += output + "\n"
		session.mutex.Unlock()
	}

	if err := scanner.Err(); err != nil {
		log.Printf("Error reading from stdout for session %s: %v", session.ID, err)
	}
}

// handleStderr handles reading from the PowerShell process stderr
func (h *Handler) handleStderr(session *Session) {
	scanner := bufio.NewScanner(session.Stderr)
	for scanner.Scan() {
		output := scanner.Text()
		log.Printf("[PowerShell STDERR][%s] %s", session.ID, output)
	}

	if err := scanner.Err(); err != nil {
		log.Printf("Error reading from stderr for session %s: %v", session.ID, err)
	}
}

// handleProcess handles process exit
func (h *Handler) handleProcess(session *Session) {
	err := session.Cmd.Wait()
	if err != nil {
		log.Printf("PowerShell process for session %s exited with error: %v", session.ID, err)
	} else {
		log.Printf("PowerShell process for session %s exited normally", session.ID)
	}

	h.mutex.Lock()
	delete(h.sessions, session.ID)
	h.mutex.Unlock()

	select {
	case session.Done <- true:
	default:
	}
}

// ExecCommand handles POST /api/sessions/{sessionId}/exec
func (h *Handler) ExecCommand(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	sessionID := vars["sessionId"]

	// Parse request body
	var req struct {
		Command string `json:"command"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid JSON payload", http.StatusBadRequest)
		return
	}

	if req.Command == "" {
		http.Error(w, "Command is required", http.StatusBadRequest)
		return
	}

	// Get session
	h.mutex.RLock()
	session, exists := h.sessions[sessionID]
	h.mutex.RUnlock()

	if !exists {
		http.Error(w, "Session not found", http.StatusNotFound)
		return
	}

	// Clear buffer
	session.mutex.Lock()
	session.Buffer = ""
	session.mutex.Unlock()

	// Create end marker
	endMarker := fmt.Sprintf("__END__%d", time.Now().UnixNano())

	// Send command with end marker
	command := fmt.Sprintf("try { (%s) | ConvertTo-Json -Depth 50 } catch { Write-Output \"{}\" }; Write-Output \"%s\"\n", req.Command, endMarker)

	_, err := session.Stdin.Write([]byte(command))
	if err != nil {
		http.Error(w, fmt.Sprintf("Failed to send command to PowerShell process: %v", err), http.StatusInternalServerError)
		return
	}

	// Wait for response with timeout
	timeout := time.After(5 * time.Minute)
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			session.mutex.RLock()
			buffer := session.Buffer
			session.mutex.RUnlock()

			if containsString(buffer, endMarker) {
				// Remove end marker
				cleaned := removeString(buffer, endMarker)
				cleaned = trimWhitespace(cleaned)

				// Try to parse as JSON
				if cleaned != "" {
					var parsed interface{}
					err := json.Unmarshal([]byte(cleaned), &parsed)
					if err != nil {
						// Return raw output with warning
						response := map[string]interface{}{
							"rawOutput": cleaned,
							"warning":   "Failed to parse as JSON",
						}
						w.Header().Set("Content-Type", "application/json")
						json.NewEncoder(w).Encode(response)
						return
					}

					// Return parsed result
					response := map[string]interface{}{
						"result": parsed,
					}
					w.Header().Set("Content-Type", "application/json")
					json.NewEncoder(w).Encode(response)
					return
				} else {
					// Return empty result
					response := map[string]interface{}{
						"result": map[string]interface{}{},
					}
					w.Header().Set("Content-Type", "application/json")
					json.NewEncoder(w).Encode(response)
					return
				}
			}
		case <-timeout:
			http.Error(w, "Command timeout after 5 minutes", http.StatusGatewayTimeout)
			return
		case <-session.Done:
			http.Error(w, "Session ended", http.StatusNotFound)
			return
		}
	}
}

// EndSession handles POST /api/sessions/{sessionId}/end
func (h *Handler) EndSession(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	sessionID := vars["sessionId"]

	// Get session
	h.mutex.RLock()
	session, exists := h.sessions[sessionID]
	h.mutex.RUnlock()

	if !exists {
		http.Error(w, "Session not found", http.StatusNotFound)
		return
	}

	// Send exit command
	_, err := session.Stdin.Write([]byte("exit\n"))
	if err != nil {
		// If we can't send exit command, just kill the process
		session.Cmd.Process.Kill()
	} else {
		// Give process time to exit gracefully
		select {
		case <-session.Done:
			// Process exited
		case <-time.After(5 * time.Second):
			// Timeout, kill process
			session.Cmd.Process.Kill()
		}
	}

	// Remove session
	h.mutex.Lock()
	delete(h.sessions, sessionID)
	h.mutex.Unlock()

	// Send response
	response := map[string]string{
		"message": fmt.Sprintf("Session %s ended", sessionID),
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

// RunWorkflow handles POST /api/workflows/{id}/run
func (h *Handler) RunWorkflow(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	workflowID := vars["id"]

	var req rewst.WorkflowRunRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid JSON payload", http.StatusBadRequest)
		return
	}

	result, err := h.rewstClient.RunWorkflow(workflowID, &req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(result)
}

// GetWorkflowStatus handles GET /api/workflows/{id}/status
func (h *Handler) GetWorkflowStatus(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	workflowID := vars["id"]

	result, err := h.rewstClient.GetWorkflowStatus(workflowID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(result)
}

// HealthCheck handles GET /api/health
func (h *Handler) HealthCheck(w http.ResponseWriter, r *http.Request) {
	response := map[string]string{
		"status":  "healthy",
		"service": "rewst-api-server",
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

// containsString checks if a string contains a substring
func containsString(s, substr string) bool {
	return len(s) >= len(substr) &&
		(len(s) == len(substr) && s == substr ||
			len(s) > len(substr) && (s == substr ||
				s[:len(substr)] == substr ||
				s[len(s)-len(substr):] == substr ||
				findString(s, substr) != -1))
}

// findString finds the index of a substring in a string
func findString(s, substr string) int {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return i
		}
	}
	return -1
}

// removeString removes all occurrences of a substring from a string
func removeString(s, substr string) string {
	result := s
	for findString(result, substr) != -1 {
		index := findString(result, substr)
		result = result[:index] + result[index+len(substr):]
	}
	return result
}

// trimWhitespace trims whitespace from a string
func trimWhitespace(s string) string {
	// Remove leading and trailing whitespace
	for len(s) > 0 && (s[0] == ' ' || s[0] == '\n' || s[0] == '\r' || s[0] == '\t') {
		s = s[1:]
	}

	for len(s) > 0 && (s[len(s)-1] == ' ' || s[len(s)-1] == '\n' || s[len(s)-1] == '\r' || s[len(s)-1] == '\t') {
		s = s[:len(s)-1]
	}

	return s
}
