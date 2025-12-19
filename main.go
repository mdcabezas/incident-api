package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	_ "github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
)

var db *sql.DB

type Incident struct {
	ID          string     `json:"id"`
	UserID      string     `json:"user_id"`
	Title       string     `json:"title"`
	Description string     `json:"description"`
	Location    string     `json:"location,omitempty"`
	Latitude    *float64   `json:"latitude,omitempty"`
	Longitude   *float64   `json:"longitude,omitempty"`
	ImageIDs    []string   `json:"image_ids"`
	Status      string     `json:"status"` // pending, in_progress, resolved
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
	SyncedAt    *time.Time `json:"synced_at,omitempty"`
	DeletedAt   *time.Time `json:"deleted_at,omitempty"`
}

type CreateIncidentRequest struct {
	ID          string   `json:"id,omitempty"` // Opcional: UUID del cliente (offline-first)
	UserID      string   `json:"user_id"`
	Title       string   `json:"title"`
	Description string   `json:"description"`
	Location    string   `json:"location,omitempty"`
	Latitude    *float64 `json:"latitude,omitempty"`
	Longitude   *float64 `json:"longitude,omitempty"`
	ImageIDs    []string `json:"image_ids"`
}

type UpdateIncidentRequest struct {
	Title       string   `json:"title,omitempty"`
	Description string   `json:"description,omitempty"`
	Location    string   `json:"location,omitempty"`
	ImageIDs    []string `json:"image_ids,omitempty"`
	Status      string   `json:"status,omitempty"`
}

type ListResponse struct {
	Total     int        `json:"total"`
	Incidents []Incident `json:"incidents"`
}

func main() {
	// Conectar a MySQL
	var err error
	dsn := os.Getenv("MYSQL_DSN_INCIDENT")
	if dsn == "" {
		dsn = "root:password@tcp(localhost:3306)/incidents_db?parseTime=true"
		log.Println("⚠️  MYSQL_DSN_INCIDENT no configurado, usando default:", dsn)
	}

	db, err = sql.Open("mysql", dsn)
	if err != nil {
		log.Fatal("Error conectando a MySQL:", err)
	}
	defer db.Close()

	// Configuración de pool
	db.SetMaxOpenConns(25)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(5 * time.Minute)

	// Verificar conexión
	if err = db.Ping(); err != nil {
		log.Fatal("Error ping a MySQL:", err)
	}
	log.Println("✅ Conectado a MySQL")

	// Crear tabla si no existe
	if err := createTable(); err != nil {
		log.Fatal("Error creando tabla:", err)
	}

	r := chi.NewRouter()

	// Middleware
	r.Use(middleware.Logger)
	r.Use(middleware.Recoverer)
	r.Use(middleware.RealIP)
	r.Use(middleware.Timeout(60 * time.Second))

	// Routes
	r.Post("/incidents", createIncidentHandler)
	r.Get("/incidents/{id}", getIncidentHandler)
	r.Get("/incidents/user/{userId}", listUserIncidentsHandler)
	r.Put("/incidents/{id}", updateIncidentHandler)
	r.Delete("/incidents/{id}", deleteIncidentHandler)
	r.Get("/health", healthHandler)

	port := ":8081"
	log.Printf("🚀 Incident API iniciada en http://localhost%s", port)
	log.Fatal(http.ListenAndServe(port, r))
}

func createTable() error {
	query := `
	CREATE TABLE IF NOT EXISTS incidents (
		id VARCHAR(36) PRIMARY KEY,
		user_id VARCHAR(100) NOT NULL,
		title VARCHAR(255) NOT NULL,
		description TEXT NOT NULL,
		location VARCHAR(500),
		latitude DECIMAL(10, 8),
		longitude DECIMAL(11, 8),
		image_ids TEXT,
		status ENUM('pending', 'in_progress', 'resolved') DEFAULT 'pending',
		created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
		updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
		synced_at TIMESTAMP NULL,
		deleted_at TIMESTAMP NULL,
		INDEX idx_user_id (user_id),
		INDEX idx_status (status),
		INDEX idx_created_at (created_at),
		INDEX idx_deleted_at (deleted_at)
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
	`
	_, err := db.Exec(query)
	if err != nil {
		return err
	}
	log.Println("✅ Tabla 'incidents' verificada/creada")
	return nil
}

func createIncidentHandler(w http.ResponseWriter, r *http.Request) {
	var req CreateIncidentRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "JSON inválido")
		return
	}

	// Validaciones
	if req.UserID == "" {
		respondError(w, http.StatusBadRequest, "user_id es requerido")
		return
	}
	if req.Title == "" {
		respondError(w, http.StatusBadRequest, "title es requerido")
		return
	}
	if req.Description == "" {
		respondError(w, http.StatusBadRequest, "description es requerida")
		return
	}

	// Generar o validar UUID (offline-first)
	var incidentID string
	if req.ID != "" {
		// Cliente envió UUID (offline-first)
		if _, err := uuid.Parse(req.ID); err != nil {
			respondError(w, http.StatusBadRequest, "ID inválido, debe ser UUID")
			return
		}
		incidentID = req.ID

		// Verificar si ya existe (idempotencia)
		var exists bool
		err := db.QueryRow("SELECT EXISTS(SELECT 1 FROM incidents WHERE id = ?)", incidentID).Scan(&exists)
		if err != nil {
			log.Printf("Error verificando existencia: %v", err)
			respondError(w, http.StatusInternalServerError, "Error interno")
			return
		}
		if exists {
			// Ya existe, retornar el existente (idempotente)
			incident, err := getIncidentByID(incidentID)
			if err != nil {
				respondError(w, http.StatusInternalServerError, "Error obteniendo incidente")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK) // 200 en vez de 201 (ya existía)
			json.NewEncoder(w).Encode(incident)
			log.Printf("✓ Incidente ya existía (idempotente): %s", incidentID)
			return
		}
	} else {
		// Generar nuevo UUID
		incidentID = uuid.New().String()
	}

	// Validar image_ids (deben ser UUIDs válidos)
	for _, imgID := range req.ImageIDs {
		if imgID != "" {
			if _, err := uuid.Parse(imgID); err != nil {
				respondError(w, http.StatusBadRequest, fmt.Sprintf("image_id inválido: %s", imgID))
				return
			}
		}
	}

	// Convertir array a string separado por comas
	imageIDsStr := strings.Join(req.ImageIDs, ",")

	// Insertar en BD
	now := time.Now()
	query := `INSERT INTO incidents (id, user_id, title, description, location, latitude, longitude, image_ids, synced_at) 
			  VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`

	_, err := db.Exec(query,
		incidentID,
		req.UserID,
		req.Title,
		req.Description,
		req.Location,
		req.Latitude,
		req.Longitude,
		imageIDsStr,
		now, // synced_at (marca cuando se sincronizó desde el cliente)
	)

	if err != nil {
		log.Printf("Error insertando incidente: %v", err)
		respondError(w, http.StatusInternalServerError, "Error guardando incidente")
		return
	}

	// Construir respuesta
	incident := Incident{
		ID:          incidentID,
		UserID:      req.UserID,
		Title:       req.Title,
		Description: req.Description,
		Location:    req.Location,
		Latitude:    req.Latitude,
		Longitude:   req.Longitude,
		ImageIDs:    req.ImageIDs,
		Status:      "pending",
		CreatedAt:   now,
		UpdatedAt:   now,
		SyncedAt:    &now,
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(incident)
	log.Printf("✓ Incidente creado: %s por usuario %s", incidentID, req.UserID)
}

func getIncidentHandler(w http.ResponseWriter, r *http.Request) {
	incidentID := chi.URLParam(r, "id")

	incident, err := getIncidentByID(incidentID)
	if err == sql.ErrNoRows {
		respondError(w, http.StatusNotFound, "Incidente no encontrado")
		return
	}
	if err != nil {
		log.Printf("Error obteniendo incidente: %v", err)
		respondError(w, http.StatusInternalServerError, "Error interno")
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(incident)
}

func listUserIncidentsHandler(w http.ResponseWriter, r *http.Request) {
	userID := chi.URLParam(r, "userId")

	// Query parameters opcionales
	status := r.URL.Query().Get("status") // pending, in_progress, resolved

	query := `SELECT id, user_id, title, description, location, latitude, longitude, 
			  image_ids, status, created_at, updated_at, synced_at, deleted_at
			  FROM incidents WHERE user_id = ? AND deleted_at IS NULL`

	args := []interface{}{userID}

	if status != "" {
		query += " AND status = ?"
		args = append(args, status)
	}

	query += " ORDER BY created_at DESC"

	rows, err := db.Query(query, args...)
	if err != nil {
		log.Printf("Error consultando incidentes: %v", err)
		respondError(w, http.StatusInternalServerError, "Error consultando BD")
		return
	}
	defer rows.Close()

	incidents := make([]Incident, 0)
	for rows.Next() {
		incident, err := scanIncident(rows)
		if err != nil {
			log.Printf("Error escaneando incidente: %v", err)
			continue
		}
		incidents = append(incidents, incident)
	}

	response := ListResponse{
		Total:     len(incidents),
		Incidents: incidents,
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

func updateIncidentHandler(w http.ResponseWriter, r *http.Request) {
	incidentID := chi.URLParam(r, "id")

	var req UpdateIncidentRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "JSON inválido")
		return
	}

	// Verificar que el incidente existe
	_, err := getIncidentByID(incidentID)
	if err == sql.ErrNoRows {
		respondError(w, http.StatusNotFound, "Incidente no encontrado")
		return
	}
	if err != nil {
		respondError(w, http.StatusInternalServerError, "Error interno")
		return
	}

	// Construir query dinámica
	updates := []string{}
	args := []interface{}{}

	if req.Title != "" {
		updates = append(updates, "title = ?")
		args = append(args, req.Title)
	}
	if req.Description != "" {
		updates = append(updates, "description = ?")
		args = append(args, req.Description)
	}
	if req.Location != "" {
		updates = append(updates, "location = ?")
		args = append(args, req.Location)
	}
	if len(req.ImageIDs) > 0 {
		// Validar UUIDs
		for _, imgID := range req.ImageIDs {
			if imgID != "" {
				if _, err := uuid.Parse(imgID); err != nil {
					respondError(w, http.StatusBadRequest, fmt.Sprintf("image_id inválido: %s", imgID))
					return
				}
			}
		}
		updates = append(updates, "image_ids = ?")
		args = append(args, strings.Join(req.ImageIDs, ","))
	}
	if req.Status != "" {
		if req.Status != "pending" && req.Status != "in_progress" && req.Status != "resolved" {
			respondError(w, http.StatusBadRequest, "status inválido")
			return
		}
		updates = append(updates, "status = ?")
		args = append(args, req.Status)
	}

	if len(updates) == 0 {
		respondError(w, http.StatusBadRequest, "No hay campos para actualizar")
		return
	}

	args = append(args, incidentID)
	query := fmt.Sprintf("UPDATE incidents SET %s WHERE id = ?", strings.Join(updates, ", "))

	_, err = db.Exec(query, args...)
	if err != nil {
		log.Printf("Error actualizando incidente: %v", err)
		respondError(w, http.StatusInternalServerError, "Error actualizando")
		return
	}

	// Obtener incidente actualizado
	incident, _ := getIncidentByID(incidentID)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(incident)
	log.Printf("✓ Incidente actualizado: %s", incidentID)
}

func deleteIncidentHandler(w http.ResponseWriter, r *http.Request) {
	incidentID := chi.URLParam(r, "id")

	// Soft delete
	query := `UPDATE incidents SET deleted_at = NOW() WHERE id = ? AND deleted_at IS NULL`
	result, err := db.Exec(query, incidentID)
	if err != nil {
		log.Printf("Error eliminando incidente: %v", err)
		respondError(w, http.StatusInternalServerError, "Error eliminando")
		return
	}

	affected, _ := result.RowsAffected()
	if affected == 0 {
		respondError(w, http.StatusNotFound, "Incidente no encontrado")
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
		"message": "Incidente eliminado",
		"id":      incidentID,
	})
	log.Printf("✓ Incidente eliminado (soft): %s", incidentID)
}

func healthHandler(w http.ResponseWriter, r *http.Request) {
	// Check BD
	err := db.Ping()
	status := "ok"
	dbStatus := "connected"

	if err != nil {
		status = "degraded"
		dbStatus = "disconnected"
		log.Printf("Health check: BD no disponible - %v", err)
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{
		"status":  status,
		"service": "incident-api",
		"db":      dbStatus,
	})
}

// Helper functions

func getIncidentByID(id string) (Incident, error) {
	query := `SELECT id, user_id, title, description, location, latitude, longitude, 
			  image_ids, status, created_at, updated_at, synced_at, deleted_at
			  FROM incidents WHERE id = ? AND deleted_at IS NULL`

	row := db.QueryRow(query, id)
	return scanIncidentRow(row)
}

func scanIncident(rows *sql.Rows) (Incident, error) {
	var incident Incident
	var imageIDsStr sql.NullString
	var location sql.NullString
	var latitude, longitude sql.NullFloat64
	var syncedAt, deletedAt sql.NullTime

	err := rows.Scan(
		&incident.ID,
		&incident.UserID,
		&incident.Title,
		&incident.Description,
		&location,
		&latitude,
		&longitude,
		&imageIDsStr,
		&incident.Status,
		&incident.CreatedAt,
		&incident.UpdatedAt,
		&syncedAt,
		&deletedAt,
	)

	if err != nil {
		return incident, err
	}

	// Convertir NULLs
	if location.Valid {
		incident.Location = location.String
	}
	if latitude.Valid {
		lat := latitude.Float64
		incident.Latitude = &lat
	}
	if longitude.Valid {
		lon := longitude.Float64
		incident.Longitude = &lon
	}
	if syncedAt.Valid {
		incident.SyncedAt = &syncedAt.Time
	}
	if deletedAt.Valid {
		incident.DeletedAt = &deletedAt.Time
	}

	// Parsear image_ids
	if imageIDsStr.Valid && imageIDsStr.String != "" {
		incident.ImageIDs = strings.Split(imageIDsStr.String, ",")
	} else {
		incident.ImageIDs = []string{}
	}

	return incident, nil
}

func scanIncidentRow(row *sql.Row) (Incident, error) {
	var incident Incident
	var imageIDsStr sql.NullString
	var location sql.NullString
	var latitude, longitude sql.NullFloat64
	var syncedAt, deletedAt sql.NullTime

	err := row.Scan(
		&incident.ID,
		&incident.UserID,
		&incident.Title,
		&incident.Description,
		&location,
		&latitude,
		&longitude,
		&imageIDsStr,
		&incident.Status,
		&incident.CreatedAt,
		&incident.UpdatedAt,
		&syncedAt,
		&deletedAt,
	)

	if err != nil {
		return incident, err
	}

	// Convertir NULLs
	if location.Valid {
		incident.Location = location.String
	}
	if latitude.Valid {
		lat := latitude.Float64
		incident.Latitude = &lat
	}
	if longitude.Valid {
		lon := longitude.Float64
		incident.Longitude = &lon
	}
	if syncedAt.Valid {
		incident.SyncedAt = &syncedAt.Time
	}
	if deletedAt.Valid {
		incident.DeletedAt = &deletedAt.Time
	}

	// Parsear image_ids
	if imageIDsStr.Valid && imageIDsStr.String != "" {
		incident.ImageIDs = strings.Split(imageIDsStr.String, ",")
	} else {
		incident.ImageIDs = []string{}
	}

	return incident, nil
}

func respondError(w http.ResponseWriter, code int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{
		"error": message,
	})
}
