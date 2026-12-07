package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"webfile/internal/archive"
	"webfile/internal/filesystem"
	"webfile/internal/operations"
)

type operationRequest struct {
	Kind          string   `json:"kind"`
	Sources       []string `json:"sources"`
	Destination   string   `json:"destination,omitempty"`
	CopyChunkMiB  int      `json:"copy_chunk_mib,omitempty"`
	ExtractLayout string   `json:"extract_layout,omitempty"`
	ExistingFiles string   `json:"existing_files,omitempty"`
	DeleteArchive bool     `json:"delete_archive,omitempty"`
}

func (s *Server) listOperations(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"operations": s.ops.List()})
}

const (
	quickTransferMaxFiles = 100
	quickTransferMaxBytes = 64 << 20
)

// quickTransfer only chooses a scheduling lane; the transfer still performs
// every resolution and permission check itself. A transfer is quick when it
// copies or moves a few small non-directory entries, or when a move is a plain
// rename: same mount, a filesystem with no-replace rename, and no existing
// target that could need a conflict decision or a copy fallback.
func (s *Server) quickTransfer(kind string, sources []string, destination string) bool {
	resolver := s.files.Resolver()
	destinationRoot, destinationPath, err := resolver.ResolveExisting(destination)
	if err != nil {
		return false
	}
	destinationInfo, err := os.Stat(destinationPath)
	if err != nil || !destinationInfo.IsDir() {
		return false
	}
	destinationMount, renameFilesystem := renameMount(destinationPath)
	renames := kind == "move" && renameFilesystem
	small := len(sources) <= quickTransferMaxFiles
	var total int64
	for _, source := range sources {
		root, path, err := resolver.ResolveEntry(source)
		if err != nil {
			return false
		}
		info, err := os.Lstat(path)
		if err != nil {
			return false
		}
		if renames {
			sourceMount, ok := mountID(path)
			_, targetErr := os.Lstat(filepath.Join(destinationPath, filepath.Base(path)))
			renames = ok && sourceMount == destinationMount && root.Name == destinationRoot.Name && errors.Is(targetErr, fs.ErrNotExist)
		}
		if info.IsDir() {
			small = false
		}
		total += info.Size()
	}
	return renames || small && total <= quickTransferMaxBytes
}

func mountID(path string) (uint64, bool) {
	var stat unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, path, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_MNT_ID, &stat); err != nil || stat.Mask&unix.STATX_MNT_ID == 0 {
		return 0, false
	}
	return stat.Mnt_id, true
}

// renameMount reports the directory's mount and whether its filesystem is
// known to support RENAME_NOREPLACE, so a move there stays a metadata rename.
func renameMount(directory string) (uint64, bool) {
	mount, ok := mountID(directory)
	if !ok {
		return 0, false
	}
	var stat unix.Statfs_t
	if err := unix.Statfs(directory, &stat); err != nil {
		return 0, false
	}
	switch uint32(stat.Type) {
	case unix.EXT4_SUPER_MAGIC, unix.XFS_SUPER_MAGIC, unix.BTRFS_SUPER_MAGIC, unix.TMPFS_MAGIC, unix.F2FS_SUPER_MAGIC:
		return mount, true
	}
	return 0, false
}

func (s *Server) startOperation(w http.ResponseWriter, r *http.Request) {
	var req operationRequest
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	req.Kind = strings.ToLower(strings.TrimSpace(req.Kind))
	switch req.Kind {
	case "copy", "move":
		if len(req.Sources) == 0 || strings.TrimSpace(req.Destination) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "sources and destination are required"})
			return
		}
		if req.CopyChunkMiB == 0 {
			req.CopyChunkMiB = 4
		}
		if req.CopyChunkMiB != 1 && req.CopyChunkMiB != 4 && req.CopyChunkMiB != 16 && req.CopyChunkMiB != 64 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "copy_chunk_mib must be 1, 4, 16 or 64"})
			return
		}
		transfer := s.files.NewTransfer(req.Kind, req.Sources, req.Destination)
		journalPrepared := false
		op := s.ops.StartTask(req.Kind, req.Sources, req.Destination, operations.TaskOptions{
			Cancellable:   true,
			CleanupPolicy: "The incomplete item is removed. Items completed before cancellation are retained.",
			Quick:         s.quickTransfer(req.Kind, req.Sources, req.Destination),
			InputHandler: func(data json.RawMessage) error {
				var decision filesystem.ConflictDecision
				if err := json.Unmarshal(data, &decision); err != nil {
					return err
				}
				return transfer.Decide(decision)
			},
		}, func(ctx context.Context, reporter operations.Reporter) error {
			if !journalPrepared {
				journalPrepared = true
				name, err := reporter.UndoJournalPath()
				if err != nil || name == "" {
					transfer.DiscardUndo()
				} else {
					if journal, err := transfer.BeginUndoJournal(name); err == nil {
						reporter.KeepUndoJournal(journal.Abort)
					}
				}
			}
			ctx = filesystem.WithCopyChunkSize(ctx, req.CopyChunkMiB*1024*1024)
			err := transfer.Run(ctx, func(p filesystem.TransferProgress) {
				reporter.UpdatePhase(p.Phase, p.BytesDone, p.BytesTotal, p.ItemsDone, p.ItemsTotal, p.Message)
			})
			var conflict *filesystem.TransferConflict
			if errors.As(err, &conflict) {
				if err := reporter.SetInput(conflict); err != nil {
					return err
				}
				return operations.ErrAwaitingInput
			}
			if err == nil {
				plan, reason := transfer.UndoPlan()
				if plan == nil {
					return reporter.SetUndo(nil, reason)
				}
				return reporter.SetUndo(plan, reason)
			}
			transfer.DiscardUndo()
			return err
		})
		writeJSON(w, http.StatusAccepted, op)

	case "delete":
		if len(req.Sources) == 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "sources are required"})
			return
		}
		op := s.ops.StartTask(req.Kind, req.Sources, "", operations.TaskOptions{
			Cancellable:   true,
			CleanupPolicy: "Deleted items cannot be recovered. Cancellation keeps items not yet deleted.",
		}, func(ctx context.Context, reporter operations.Reporter) error {
			reporter.Report(operations.ProgressUpdate{Phase: "scanning", Message: "Scanning"})
			counts := make([]int64, len(req.Sources))
			var total, deleted int64
			countValid := true
			for index, source := range req.Sources {
				count, err := s.files.CountDeleteEntries(ctx, source)
				if err != nil {
					return err
				}
				counts[index] = count
				total += count
			}
			for index, source := range req.Sources {
				if err := ctx.Err(); err != nil {
					return err
				}
				message := "Deleting " + path.Base(filesystem.CleanVirtual(source))
				before := deleted
				countedTotal := total
				if err := s.files.DeleteWithProgress(ctx, source, func(count int64) {
					deleted = before + count
					// If concurrent changes invalidate the snapshot, keep reporting
					// actual removals without claiming a percentage we no longer know.
					countValid = countValid && deleted <= total
					progressTotal := total
					if !countValid {
						progressTotal = 0
					}
					reporter.Report(operations.ProgressUpdate{Phase: "deleting", Message: message,
						ProgressDone: deleted, ProgressTotal: progressTotal, ProgressUnit: operations.ProgressUnitItems,
						ItemsDone: deleted, ItemsTotal: progressTotal})
				}); err != nil {
					return err
				}
				// Reconcile disappeared entries and overlapping selections before
				// proceeding to the next source; completion uses actual removals.
				total = max(deleted, countedTotal+deleted-before-counts[index])
			}
			reporter.UpdatePhase("deleting", 0, 0, deleted, deleted, fmt.Sprintf("Deleted %d items", deleted))
			return nil
		})
		writeJSON(w, http.StatusAccepted, op)

	case "extract":
		if len(req.Sources) == 0 || strings.TrimSpace(req.Destination) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "archive sources and destination are required"})
			return
		}
		layout := strings.TrimSpace(req.ExtractLayout)
		seen := make(map[string]bool)
		sources := make([]string, 0, len(req.Sources))
		for _, source := range req.Sources {
			source = archive.FirstVolume(filesystem.CleanVirtual(source))
			if !seen[source] {
				sources = append(sources, source)
				seen[source] = true
			}
		}
		req.Sources = sources
		if layout == "" && len(req.Sources) != 1 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "extract_layout is required for multiple archives"})
			return
		}
		if layout != "" && layout != "separate_directories" && layout != "here" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "extract_layout must be separate_directories or here"})
			return
		}
		policy := archive.ExistingFilePolicy(req.ExistingFiles)
		if policy == archive.ExistingFilesFail {
			policy = archive.ExistingFilesSkip
		}
		if policy != archive.ExistingFilesSkip && policy != archive.ExistingFilesOverwrite {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "existing_files must be skip or overwrite"})
			return
		}
		destinations := make([]string, len(req.Sources))
		for index, source := range req.Sources {
			if !supportedArchivePath(source) {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "all sources must be supported archives"})
				return
			}
			destinations[index] = req.Destination
			if layout == "separate_directories" {
				destinations[index] = path.Join(req.Destination, archiveNameWithoutExtension(path.Base(filesystem.CleanVirtual(source))))
			}
		}
		started := make([]operations.Operation, 0, len(req.Sources))
		for index, source := range req.Sources {
			started = append(started, s.startExtractOperation(source, destinations[index], policy, req.DeleteArchive))
		}
		if layout == "" {
			writeJSON(w, http.StatusAccepted, started[0])
		} else {
			writeJSON(w, http.StatusAccepted, map[string]any{"operations": started})
		}

	case "archive":
		if len(req.Sources) != 1 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "one folder source is required"})
			return
		}
		source := filesystem.CleanVirtual(req.Sources[0])
		op := s.ops.StartTask("archive", []string{source}, "", operations.TaskOptions{
			Cancellable:   true,
			CleanupPolicy: "The incomplete archive is removed. A completed archive is removed after it is downloaded.",
			Cleanup: func(_ context.Context, operation operations.Operation) error {
				return removeArchiveArtifacts(s.archiveDir, operation.ID)
			},
		}, func(ctx context.Context, reporter operations.Reporter) error {
			if strings.TrimSpace(s.archiveDir) == "" {
				return errors.New("archive download storage is not configured")
			}
			if err := os.MkdirAll(s.archiveDir, 0o700); err != nil {
				return err
			}
			partialPath := filepath.Join(s.archiveDir, reporter.ID()+".partial.zip")
			completedPath := filepath.Join(s.archiveDir, reporter.ID()+".zip")
			defer func() { _ = os.Remove(partialPath) }()
			result, err := s.extractor.CreateFolderArchive(ctx, source, partialPath, func(progress archive.Progress) {
				reporter.Report(operations.ProgressUpdate{
					Phase: progress.Phase, Message: progress.Message,
					ProgressDone: progress.BytesDone, ProgressTotal: progress.BytesTotal,
					ProgressUnit: operations.ProgressUnitBytes,
					BytesDone:    progress.BytesDone, BytesTotal: progress.BytesTotal,
					ItemsDone: progress.ItemsDone, ItemsTotal: progress.ItemsTotal,
				})
			})
			if err != nil {
				return err
			}
			if err := os.Rename(partialPath, completedPath); err != nil {
				return fmt.Errorf("publish archive: %w", err)
			}
			reporter.Report(operations.ProgressUpdate{
				Phase: "ready", Message: fmt.Sprintf("Ready to download · %d files", result.Files),
				ProgressDone: result.Bytes, ProgressTotal: result.Bytes, ProgressUnit: operations.ProgressUnitBytes,
				BytesDone: result.Bytes, BytesTotal: result.Bytes, ItemsDone: result.Files, ItemsTotal: result.Files,
			})
			return nil
		})
		writeJSON(w, http.StatusAccepted, op)

	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "kind must be copy, move, delete, extract or archive"})
	}
}

func (s *Server) startExtractOperation(source, destination string, policy archive.ExistingFilePolicy, deleteArchive bool) operations.Operation {
	var recoveryError error
	return s.ops.StartTask("extract", []string{source}, destination, operations.TaskOptions{
		Cancellable:   true,
		CleanupPolicy: "Publication is rolled back on cancellation. If restoration fails, recovery files are retained and their location is reported.",
		Cleanup:       func(context.Context, operations.Operation) error { return recoveryError },
	}, func(ctx context.Context, reporter operations.Reporter) error {
		defer s.files.InvalidateFolderSizes(destination)
		defer func() {
			if !s.ops.HasQueuedKind("extract") {
				s.archivePassword.Clear()
			}
		}()
		reporter.SetState(operations.StatePreparing, "preparing", "Preparing archive")
		lastPassword := ""
		passwordProvider := func(waitCtx context.Context, incorrect bool) (string, error) {
			if incorrect {
				s.archivePassword.Clear()
			} else if cached, ok := s.archivePassword.Get(); ok {
				lastPassword = cached
				reporter.SetState(operations.StateRunning, "checking_password", "Checking saved password")
				return cached, nil
			}
			message := "Password required"
			if incorrect {
				message = "Incorrect password — try again"
			}
			value, err := s.passwords.Wait(waitCtx, reporter.ID(), func() {
				reporter.SetState(operations.StateAwaitingInput, "awaiting_password", message)
			})
			if err != nil {
				return "", err
			}
			lastPassword = value
			reporter.SetState(operations.StateRunning, "checking_password", "Checking password")
			return value, nil
		}
		result, err := s.extractor.ExtractInteractiveWithOptions(ctx, source, destination, passwordProvider, func(progress archive.Progress) {
			if progress.Phase == "extracting" && progress.PercentKnown {
				reporter.Report(operations.ProgressUpdate{
					Phase: progress.Phase, Message: progress.Message,
					ProgressDone: int64(progress.Percent), ProgressTotal: 100,
					ProgressUnit: operations.ProgressUnitPercent,
				})
			} else if progress.Phase == "extracting" {
				reporter.Report(operations.ProgressUpdate{
					Phase: progress.Phase, Message: progress.Message,
				})
			} else {
				reporter.Report(operations.ProgressUpdate{
					Phase: progress.Phase, Message: progress.Message,
					ProgressDone: progress.ItemsDone, ProgressTotal: progress.ItemsTotal,
					ProgressUnit: operations.ProgressUnitItems,
					ItemsDone:    progress.ItemsDone, ItemsTotal: progress.ItemsTotal,
				})
			}
		}, archive.ExtractOptions{ExistingFiles: policy, DeleteArchive: deleteArchive})
		var recovery *archive.PublicationRecoveryError
		if errors.As(err, &recovery) {
			recoveryError = err
		}
		if err == nil {
			if lastPassword != "" {
				s.archivePassword.Set(lastPassword)
			}
			message := fmt.Sprintf("Extracted %d files", result.Extracted)
			if result.Skipped > 0 {
				message += fmt.Sprintf(" · skipped %d existing files", result.Skipped)
			}
			if result.ArchiveDeleted {
				message += " · archive deleted"
				s.files.InvalidateFolderSizes(source)
				s.invalidateDestination(path.Dir(filesystem.CleanVirtual(source)))
			} else if result.ArchiveRetained != "" {
				message += " · " + result.ArchiveRetained
			}
			total := result.Extracted + result.Skipped
			reporter.Report(operations.ProgressUpdate{
				Phase: "publishing", Message: message, ProgressDone: int64(total),
				ProgressTotal: int64(total), ProgressUnit: operations.ProgressUnitItems,
				ItemsDone: int64(total), ItemsTotal: int64(total),
			})
			s.invalidateDestination(destination)
		}
		return err
	})
}

var archiveExtensions = []string{".tar.bz2", ".tar.gz", ".tar.xz", ".zip", ".7z", ".rar", ".tar", ".tgz"}

func supportedArchivePath(value string) bool {
	lower := strings.ToLower(path.Base(filesystem.CleanVirtual(value)))
	if archive.IsMultipart(lower) {
		return true
	}
	for _, extension := range archiveExtensions {
		if strings.HasSuffix(lower, extension) {
			return true
		}
	}
	return false
}

func archiveNameWithoutExtension(name string) string {
	if archive.IsMultipart(name) {
		name = name[:strings.LastIndex(name, ".")]
	}
	lower := strings.ToLower(name)
	for _, extension := range archiveExtensions {
		if strings.HasSuffix(lower, extension) {
			return name[:len(name)-len(extension)]
		}
	}
	return name
}

func (s *Server) submitOperationPassword(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Password string `json:"password"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if err := s.passwords.Submit(r.PathValue("id"), req.Password); err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true})
}

func (s *Server) submitOperationInput(w http.ResponseWriter, r *http.Request) {
	var decision filesystem.ConflictDecision
	if err := decodeJSON(r, &decision); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	data, _ := json.Marshal(decision)
	operation, err := s.ops.SubmitInput(r.PathValue("id"), data)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusAccepted, operation)
}

func (s *Server) invalidateDestination(destination string) {
	resolver := s.files.Resolver()
	if _, absolute, err := resolver.ResolveExisting(destination); err == nil {
		s.watch.Invalidate(absolute, "operation")
	}
	parent := path.Dir(filesystem.CleanVirtual(destination))
	if _, absolute, err := resolver.ResolveExisting(parent); err == nil {
		s.watch.Invalidate(absolute, "operation")
	}
}

func (s *Server) cancelOperation(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID string `json:"id"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if !s.ops.Cancel(req.ID) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "operation is not running"})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true})
}

func (s *Server) pauseOperation(w http.ResponseWriter, r *http.Request) {
	s.setOperationPaused(w, r, true)
}
func (s *Server) resumeOperation(w http.ResponseWriter, r *http.Request) {
	s.setOperationPaused(w, r, false)
}
func (s *Server) setOperationPaused(w http.ResponseWriter, r *http.Request, paused bool) {
	op, err := s.ops.SetPaused(r.PathValue("id"), paused)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, op)
}

func (s *Server) reorderOperation(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Direction string `json:"direction"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	direction := 0
	if req.Direction == "up" {
		direction = -1
	} else if req.Direction == "down" {
		direction = 1
	} else {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "direction must be up or down"})
		return
	}
	operation, moved := s.ops.MoveQueued(r.PathValue("id"), direction)
	if !moved {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "operation cannot be moved"})
		return
	}
	writeJSON(w, http.StatusOK, operation)
}

func (s *Server) downloadOperationArtifact(w http.ResponseWriter, r *http.Request) {
	operation, ok := s.ops.Get(r.PathValue("id"))
	if !ok || operation.Kind != "archive" {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "archive task not found"})
		return
	}
	if operation.State != operations.StateCompleted {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "archive is not ready to download"})
		return
	}
	if operation.Phase == "downloaded" || operation.Phase == "unavailable" {
		writeJSON(w, http.StatusGone, map[string]string{"error": "archive download is no longer available"})
		return
	}
	if strings.TrimSpace(s.archiveDir) == "" {
		writeJSON(w, http.StatusGone, map[string]string{"error": "archive download is no longer available"})
		return
	}
	filePath := filepath.Join(s.archiveDir, operation.ID+".zip")
	file, err := os.Open(filePath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			s.ops.MarkArtifactUnavailable(operation.ID)
			writeJSON(w, http.StatusGone, map[string]string{"error": "archive download is no longer available"})
			return
		}
		writeError(w, err)
		return
	}
	closed := false
	defer func() {
		if !closed {
			_ = file.Close()
		}
	}()
	info, err := file.Stat()
	if err != nil {
		writeError(w, err)
		return
	}
	name := "folder.zip"
	if len(operation.Sources) == 1 {
		name = path.Base(filesystem.CleanVirtual(operation.Sources[0])) + ".zip"
	}
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename*=UTF-8''%s", url.PathEscape(name)))
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	written, copyErr := io.Copy(w, file)
	closeErr := file.Close()
	closed = true
	if copyErr != nil || closeErr != nil || written != info.Size() {
		slog.Warn("folder archive download interrupted", "operation", operation.ID, "written", written, "expected", info.Size(), "copy_error", copyErr, "close_error", closeErr)
		return
	}
	if err := os.Remove(filePath); err != nil {
		slog.Error("remove downloaded folder archive", "operation", operation.ID, "path", filePath, "error", err)
		return
	}
	s.ops.MarkArtifactDownloaded(operation.ID)
}

func removeArchiveArtifacts(directory, id string) error {
	if strings.TrimSpace(directory) == "" {
		return nil
	}
	var result error
	for _, suffix := range []string{".partial.zip", ".zip"} {
		if err := os.Remove(filepath.Join(directory, id+suffix)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			result = errors.Join(result, err)
		}
	}
	return result
}

func (s *Server) cleanOrphanArchives() error {
	if strings.TrimSpace(s.archiveDir) == "" {
		return nil
	}
	entries, err := os.ReadDir(s.archiveDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var result error
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), ".zip") {
			continue
		}
		id := strings.TrimSuffix(strings.TrimSuffix(entry.Name(), ".zip"), ".partial")
		if operation, exists := s.ops.Get(id); exists && operation.Kind == "archive" {
			switch operation.State {
			case operations.StateQueued, operations.StatePreparing, operations.StateAwaitingInput, operations.StateRunning, operations.StateCancelling, operations.StateCleaningUp:
				continue
			case operations.StateCompleted:
				if operation.Phase == "completed" && !strings.HasSuffix(entry.Name(), ".partial.zip") {
					continue
				}
			}
		}
		if err := os.Remove(filepath.Join(s.archiveDir, entry.Name())); err != nil && !errors.Is(err, fs.ErrNotExist) {
			result = errors.Join(result, err)
		}
	}
	return result
}

func (s *Server) clearOperationHistory(w http.ResponseWriter, r *http.Request) {
	completed := s.ops.List()
	removed, err := s.ops.ClearHistory()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not clear task history"})
		return
	}
	for _, operation := range completed {
		if operation.Kind == "archive" && operation.FinishedAt != nil {
			_ = removeArchiveArtifacts(s.archiveDir, operation.ID)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"removed": removed})
}

func (s *Server) removeOperationHistory(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	operation, exists := s.ops.Get(id)
	removed, err := s.ops.RemoveHistory(id)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not remove task history"})
		return
	}
	if !removed {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "task is active or no longer exists"})
		return
	}
	if exists && operation.Kind == "archive" {
		_ = removeArchiveArtifacts(s.archiveDir, operation.ID)
	}
	writeJSON(w, http.StatusOK, map[string]any{"removed": true})
}
