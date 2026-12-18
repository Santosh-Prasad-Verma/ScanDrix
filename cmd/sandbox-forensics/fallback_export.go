package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/scandrix/backend/internal/sandbox/contracts"
)

type fallbackForensicProvider interface {
	contracts.RemoteSandboxLister
	contracts.RemoteSandboxDestroyer
}

type fallbackForensicConfig struct {
	TargetEnv     string
	AllEnvs       bool
	SandboxIDs    map[string]struct{}
	OutDir        string
	ConfirmDelete bool
}

type fallbackDeletionResult struct {
	ExternalID string `json:"external_id"`
	State      string `json:"state"`
	Deleted    bool   `json:"deleted"`
	Error      string `json:"error,omitempty"`
}

type fallbackForensicReport struct {
	Provider         string                   `json:"provider"`
	ExportedAt       time.Time                `json:"exported_at"`
	OutDir           string                   `json:"out_dir"`
	TargetEnv        string                   `json:"target_env,omitempty"`
	AllEnvs          bool                     `json:"all_envs"`
	MatchedSandboxes int                      `json:"matched_sandboxes"`
	RunningCount     int                      `json:"running_count"`
	PausedCount      int                      `json:"paused_count"`
	DeletedCount     int                      `json:"deleted_count"`
	DeleteErrors     int                      `json:"delete_errors"`
	ArtifactFile     string                   `json:"artifact_file"`
	SHA256           string                   `json:"sha256"`
	Deletions        []fallbackDeletionResult `json:"deletions,omitempty"`
}

func runFallbackForensicExport(ctx context.Context, prov fallbackForensicProvider, cfg fallbackForensicConfig) (*fallbackForensicReport, error) {
	if prov == nil {
		return nil, errors.New("fallback forensic provider is nil")
	}
	outDir := strings.TrimSpace(cfg.OutDir)
	if outDir == "" {
		return nil, errors.New("OutDir is required before listing or deleting sandboxes")
	}
	envFilter := contracts.NormalizeEnvTag(cfg.TargetEnv)
	if !cfg.AllEnvs && envFilter == "" {
		return nil, errors.New("TargetEnv is required (or pass -all-envs=true explicitly) to prevent cross-environment access")
	}
	if cfg.AllEnvs {
		envFilter = ""
	}
	if err := os.MkdirAll(outDir, 0o750); err != nil {
		return nil, fmt.Errorf("create forensic output dir: %w", err)
	}

	var listed []contracts.RemoteSandboxSummary
	if cfg.AllEnvs {
		envs := []string{"production", "staging", "development"}
		if extra := contracts.NormalizeEnvTag(cfg.TargetEnv); extra != "" {
			seenEnv := false
			for _, e := range envs {
				if e == extra {
					seenEnv = true
					break
				}
			}
			if !seenEnv {
				envs = append(envs, extra)
			}
		}
		seenIDs := make(map[string]struct{})
		for _, e := range envs {
			batch, lErr := prov.ListRemoteSandboxes(ctx, e)
			if lErr != nil {
				return nil, fmt.Errorf("list %s sandboxes (env=%s): %w", prov.ProviderName(), e, lErr)
			}
			for _, rec := range batch {
				if _, dup := seenIDs[rec.ExternalID]; dup {
					continue
				}
				seenIDs[rec.ExternalID] = struct{}{}
				listed = append(listed, rec)
			}
		}
	} else {
		var err error
		listed, err = prov.ListRemoteSandboxes(ctx, envFilter)
		if err != nil {
			return nil, fmt.Errorf("list %s sandboxes: %w", prov.ProviderName(), err)
		}
	}

	matched := make([]contracts.RemoteSandboxSummary, 0, len(listed))
	runCnt, pauseCnt := 0, 0
	for _, rec := range listed {
		if len(cfg.SandboxIDs) > 0 {
			if _, ok := cfg.SandboxIDs[rec.ExternalID]; !ok {
				continue
			}
		}
		if strings.EqualFold(strings.TrimSpace(rec.State), "paused") {
			pauseCnt++
		} else {
			runCnt++
		}
		matched = append(matched, rec)
	}

	artifactPath := filepath.Join(outDir, prov.ProviderName()+"_sandboxes.json")
	payload, err := json.MarshalIndent(map[string]any{
		"provider":    prov.ProviderName(),
		"exported_at": time.Now().UTC(),
		"target_env":  envFilter,
		"all_envs":    cfg.AllEnvs,
		"sandboxes":   matched,
	}, "", "  ")
	if err != nil {
		return nil, err
	}
	payload = append(payload, '\n')
	if err := os.WriteFile(artifactPath, payload, 0o640); err != nil {
		return nil, fmt.Errorf("write forensic artifact: %w", err)
	}
	sum := sha256.Sum256(payload)

	rep := &fallbackForensicReport{
		Provider:         prov.ProviderName(),
		ExportedAt:       time.Now().UTC(),
		OutDir:           outDir,
		TargetEnv:        envFilter,
		AllEnvs:          cfg.AllEnvs,
		MatchedSandboxes: len(matched),
		RunningCount:     runCnt,
		PausedCount:      pauseCnt,
		ArtifactFile:     artifactPath,
		SHA256:           hex.EncodeToString(sum[:]),
	}

	if cfg.ConfirmDelete {
		for _, rec := range matched {
			dErr := prov.DestroyExternal(ctx, rec.ExternalID)
			if dErr != nil {
				rep.DeleteErrors++
				rep.Deletions = append(rep.Deletions, fallbackDeletionResult{
					ExternalID: rec.ExternalID,
					State:      rec.State,
					Deleted:    false,
					Error:      dErr.Error(),
				})
				continue
			}
			rep.DeletedCount++
			rep.Deletions = append(rep.Deletions, fallbackDeletionResult{
				ExternalID: rec.ExternalID,
				State:      rec.State,
				Deleted:    true,
			})
		}
	}
	return rep, nil
}
