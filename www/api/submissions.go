package api

import (
	"archive/zip"
	"cmp"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/dbaseqp/Quotient/engine/db"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

func portableSubmissionComponent(name string) bool {
	if len(name) == 0 || len(name) > 255 || !utf8.ValidString(name) ||
		name[0] == ' ' || name[len(name)-1] == ' ' || name[len(name)-1] == '.' {
		return false
	}
	if strings.ContainsAny(name, `/\:*?"<>|`) || strings.ContainsFunc(name, unicode.IsControl) {
		return false
	}

	// Windows device names are reserved even with an extension.
	stem, _, _ := strings.Cut(name, ".")
	stem = strings.ToUpper(strings.TrimRight(stem, " "))
	switch stem {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
		return false
	}
	if strings.HasPrefix(stem, "COM") || strings.HasPrefix(stem, "LPT") {
		switch stem[3:] {
		case "1", "2", "3", "4", "5", "6", "7", "8", "9", "¹", "²", "³":
			return false
		}
	}
	return true
}

func (a *API) CreateSubmission(w http.ResponseWriter, r *http.Request) {
	// Judge the submission by when it arrived, not when a large upload finished.
	receivedAt := time.Now()
	temp, err := strconv.ParseUint(r.PathValue("id"), 10, 32)
	if err != nil {
		WriteJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid inject id"})
		return
	}
	injectID := uint(temp)
	teamID, hasTeam := CallerTeamID(r.Context())
	if !hasTeam {
		// A submission needs a team to attribute it to. Without one the
		// insert fails on the team_id foreign key and surfaces as a 500.
		WriteJSON(w, http.StatusForbidden, map[string]any{"error": "Your account is not associated with a team"})
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 50<<20) // 50 MB
	err = r.ParseMultipartForm(50 << 20)
	if err != nil {
		WriteJSON(w, http.StatusBadRequest, map[string]any{"error": "Error parsing the form"})
		return
	}

	if len(r.MultipartForm.File) == 0 {
		WriteJSON(w, http.StatusBadRequest, map[string]any{"error": "No file uploaded"})
		return
	}

	file, fileHeader, err := r.FormFile("file")
	if err != nil {
		WriteJSON(w, http.StatusBadRequest, map[string]any{"error": "Error retrieving the file"})
		return
	}
	// nolint:errcheck
	defer file.Close()

	if !portableSubmissionComponent(fileHeader.Filename) {
		WriteJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid submission filename"})
		return
	}

	submission := db.SubmissionSchema{
		TeamID:             teamID,
		InjectID:           injectID,
		SubmissionTime:     receivedAt,
		SubmissionFileName: fileHeader.Filename,
	}

	injects, err := a.eng.DB.GetInjects()
	if err != nil {
		WriteJSON(w, http.StatusInternalServerError, map[string]any{"error": "Error retrieving the injects"})
		return
	}

	idx := slices.IndexFunc(injects, func(i db.InjectSchema) bool { return i.ID == injectID })
	roles := CallerRoles(r.Context())
	// An inject a team cannot see yet (GetInjects hides it) does not exist for it.
	if idx < 0 || (!slices.Contains(roles, "admin") && !slices.Contains(roles, "inject") && receivedAt.Before(injects[idx].OpenTime)) {
		WriteJSON(w, http.StatusNotFound, map[string]any{"error": "Inject not found"})
		return
	}
	inject := injects[idx]

	if submission.SubmissionTime.After(inject.CloseTime) {
		WriteJSON(w, http.StatusBadRequest, map[string]any{"error": "Inject is closed"})
		return
	}

	submission, err = a.eng.DB.CreateSubmission(submission)
	if err != nil {
		WriteJSON(w, http.StatusInternalServerError, map[string]any{"error": "Error creating the submission"})
		return
	}

	subDir := fmt.Sprintf("%d/%d/%d", injectID, teamID, submission.Version)
	err = SafeMkdirAll("submissions", subDir, 0750)
	if err != nil {
		WriteJSON(w, http.StatusInternalServerError, map[string]any{"error": "Error creating directories"})
		return
	}

	uploadDir := filepath.Join("submissions", subDir)
	out, err := SafeCreate(uploadDir, fileHeader.Filename)
	if err != nil {
		WriteJSON(w, http.StatusInternalServerError, map[string]any{"error": "Error creating the file"})
		return
	}
	// nolint:errcheck
	defer out.Close()

	if _, err = io.Copy(out, file); err != nil {
		WriteJSON(w, http.StatusInternalServerError, map[string]any{"error": "Error writing the file"})
		return
	}

	WriteJSON(w, http.StatusCreated, map[string]any{"message": "Inject submitted successfully"})
}

func (a *API) DownloadSubmissionFile(w http.ResponseWriter, r *http.Request) {
	temp, err := strconv.ParseUint(r.PathValue("id"), 10, 32)
	if err != nil {
		WriteJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid inject id"})
		return
	}
	injectID := uint(temp)

	temp, err = strconv.ParseUint(r.PathValue("team"), 10, 32)
	if err != nil {
		WriteJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid team id"})
		return
	}
	teamID := uint(temp)

	temp, err = strconv.ParseUint(r.PathValue("version"), 10, 32)
	if err != nil {
		WriteJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid version"})
		return
	}
	version := uint(temp)

	// Validate version fits in int to prevent overflow
	if version > math.MaxInt {
		WriteJSON(w, http.StatusBadRequest, map[string]any{"error": "Version out of range"})
		return
	}

	if !requireOwnTeam(w, r, teamID, "admin", "inject") {
		return
	}

	submissions, err := a.eng.DB.GetSubmissionsForInject(injectID)
	if err != nil {
		WriteJSON(w, http.StatusInternalServerError, map[string]any{"error": "Error retrieving the submission"})
		return
	}

	var submission db.SubmissionSchema
	for _, s := range submissions {
		if s.InjectID == injectID && s.TeamID == teamID && s.Version == int(version) {
			submission = s
			break
		}
	}

	if submission.Version == 0 { // use version because schema has no id
		WriteJSON(w, http.StatusNotFound, map[string]any{"error": "Submission not found"})
		return
	}

	baseDir := fmt.Sprintf("submissions/%d/%d/%d", injectID, teamID, version)
	file, err := SafeOpen(baseDir, submission.SubmissionFileName)
	if err != nil {
		WriteJSON(w, http.StatusNotFound, map[string]any{"error": "File not found"})
		return
	}
	// nolint:errcheck
	defer file.Close()

	w.Header().Set("Content-Disposition", "attachment; filename="+submission.SubmissionFileName)
	w.Header().Set("Content-Type", "application/octet-stream")
	if _, err := io.Copy(w, file); err != nil {
		WriteJSON(w, http.StatusInternalServerError, map[string]any{"error": "Error sending the file"})
		return
	}
}

var submissionZIPFold = cases.Fold()

func submissionZIPName(s db.SubmissionSchema, usedDirs map[string]struct{}) string {
	// Allocate one directory per entry so teams and duplicate versions cannot alias on extraction.
	claim := func(dir string) bool {
		// Account for both Windows uppercase matching and Unicode caseless matching.
		key := norm.NFC.String(submissionZIPFold.String(strings.ToUpper(norm.NFD.String(dir))))
		if _, ok := usedDirs[key]; ok {
			return false
		}
		usedDirs[key] = struct{}{}
		return true
	}

	var dir string
	if portableSubmissionComponent(s.Team.Name) {
		dir = fmt.Sprintf("%s_v%d", s.Team.Name, s.Version)
	}
	if !portableSubmissionComponent(dir) || !claim(dir) {
		fallback := fmt.Sprintf("team-%d_v%d", s.TeamID, s.Version)
		dir = fallback
		for suffix := 2; !claim(dir); suffix++ {
			dir = fallback + "-" + strconv.Itoa(suffix)
		}
	}

	name := s.SubmissionFileName
	if !portableSubmissionComponent(name) {
		name = "submission"
	}
	return dir + "/" + name
}

func (a *API) DownloadAllSubmissions(w http.ResponseWriter, r *http.Request) {
	temp, err := strconv.ParseUint(r.PathValue("id"), 10, 32)
	if err != nil {
		WriteJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid inject id"})
		return
	}
	injectID := uint(temp)

	if _, err := a.eng.DB.GetInjectByID(injectID); err != nil {
		WriteJSON(w, http.StatusNotFound, map[string]any{"error": "Inject not found"})
		return
	}

	submissions, err := a.eng.DB.GetSubmissionsForInject(injectID)
	if err != nil {
		WriteJSON(w, http.StatusInternalServerError, map[string]any{"error": "Error retrieving submissions"})
		return
	}

	if len(submissions) == 0 {
		WriteJSON(w, http.StatusNotFound, map[string]any{"error": "No submissions found"})
		return
	}

	filename := fmt.Sprintf("inject%d_submissions.zip", injectID)
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	w.Header().Set("Content-Type", "application/zip")

	zipWriter := zip.NewWriter(w)
	// nolint:errcheck
	defer zipWriter.Close()

	// The DB does not order submissions; give colliding names stable precedence.
	slices.SortFunc(submissions, func(a, b db.SubmissionSchema) int {
		if order := cmp.Compare(a.TeamID, b.TeamID); order != 0 {
			return order
		}
		if order := cmp.Compare(a.Version, b.Version); order != 0 {
			return order
		}
		return cmp.Compare(a.SubmissionFileName, b.SubmissionFileName)
	})
	usedDirs := make(map[string]struct{}, len(submissions))
	for _, submission := range submissions {
		baseDir := fmt.Sprintf("submissions/%d/%d/%d", injectID, submission.TeamID, submission.Version)
		file, err := SafeOpen(baseDir, submission.SubmissionFileName)
		if err != nil {
			continue
		}

		zipPath := submissionZIPName(submission, usedDirs)
		zipEntry, err := zipWriter.Create(zipPath)
		if err != nil {
			slog.Error("failed to create zip entry", "path", zipPath, "error", err)
			if err := file.Close(); err != nil {
				slog.Error("failed to close file", "path", zipPath, "error", err)
			}
			continue
		}

		if _, err := io.Copy(zipEntry, file); err != nil {
			slog.Error("failed to copy file to zip", "path", zipPath, "error", err)
		}
		if err := file.Close(); err != nil {
			slog.Error("failed to close file", "path", zipPath, "error", err)
		}
	}
}
