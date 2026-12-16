// Tencent is pleased to support the open source community by making bkunifylogbeat 蓝鲸日志采集器 available.
//
// Copyright (C) 2021 THL A29 Limited, a Tencent company.  All rights reserved.
//
// bkunifylogbeat 蓝鲸日志采集器 is licensed under the MIT License.
// See the LICENSE file for details.

package beater

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/elastic/beats/filebeat/harvester"
	"github.com/elastic/beats/filebeat/input/file"
	"github.com/elastic/beats/libbeat/common/match"

	cfg "github.com/TencentBlueKing/bkunifylogbeat/config"
)

const beatsRecursiveGlobDepth uint8 = 8

// ActiveMatchedFile describes one concrete file discovered by a task matcher
// along with whether its unseen start mode (from start vs EOF) is reliably known.
type ActiveMatchedFile struct {
	Path           string
	TailFiles      bool
	StartModeKnown bool
}

type taskFileMatchConfig struct {
	Paths         []string        `config:"paths"`
	RecursiveGlob bool            `config:"recursive_glob.enabled"`
	ExcludeFiles  []match.Matcher `config:"exclude_files"`
	IgnoreOlder   time.Duration   `config:"ignore_older"`
	TailFiles     bool            `config:"tail_files"`
}

func parseTaskFileMatchConfig(tc *cfg.TaskConfig) (taskFileMatchConfig, bool, error) {
	opts := taskFileMatchConfig{
		RecursiveGlob: true,
		TailFiles:     false,
	}
	if tc == nil {
		return opts, false, nil
	}
	if tc.Type != "" && tc.Type != "log" && tc.Type != "docker" {
		opts.Paths = tc.Paths
		return opts, false, nil
	}
	if tc.RawConfig == nil {
		opts.Paths = tc.Paths
		return opts, false, nil
	}
	if err := tc.RawConfig.Unpack(&opts); err != nil {
		return opts, false, fmt.Errorf("unpack file matcher options for task %s: %w", tc.ID, err)
	}
	if len(opts.Paths) == 0 {
		opts.Paths = tc.Paths
	}
	return opts, true, nil
}

func expandTaskGlobPatterns(paths []string, recursiveGlob bool) ([]string, error) {
	expanded := make([]string, 0, len(paths))
	for _, p := range paths {
		var patterns []string
		if recursiveGlob {
			var err error
			patterns, err = file.GlobPatterns(p, beatsRecursiveGlobDepth)
			if err != nil {
				return nil, fmt.Errorf("expand recursive glob %q: %w", p, err)
			}
		} else {
			patterns = []string{p}
		}
		for _, pat := range patterns {
			absPat, err := filepath.Abs(pat)
			if err != nil {
				return nil, fmt.Errorf("normalize path pattern %q: %w", pat, err)
			}
			expanded = append(expanded, absPat)
		}
	}
	return expanded, nil
}

// matchTaskFiles discovers active concrete files for tc using the same
// recursive_glob.enabled (depth 8), filepath.Abs normalization, exclude_files,
// and optional ignore_older rules as Beats' filebeat/input/log.
func matchTaskFiles(tc *cfg.TaskConfig, applyIgnoreOlder bool) ([]ActiveMatchedFile, bool, error) {
	opts, startModeKnown, err := parseTaskFileMatchConfig(tc)
	if err != nil {
		return nil, false, err
	}
	patterns, err := expandTaskGlobPatterns(opts.Paths, opts.RecursiveGlob)
	if err != nil {
		return nil, false, err
	}

	seen := make(map[string]struct{})
	var matched []ActiveMatchedFile
	for _, pattern := range patterns {
		paths, err := filepath.Glob(pattern)
		if err != nil {
			return nil, false, fmt.Errorf("glob pattern %q: %w", pattern, err)
		}
		for _, matchPath := range paths {
			absPath := filepath.Clean(matchPath)
			if len(opts.ExcludeFiles) > 0 && harvester.MatchAny(opts.ExcludeFiles, absPath) {
				continue
			}
			info, statErr := os.Stat(absPath)
			if statErr != nil {
				if os.IsNotExist(statErr) {
					continue
				}
				return nil, false, statErr
			}
			if info.IsDir() {
				continue
			}
			if applyIgnoreOlder && opts.IgnoreOlder > 0 && time.Since(info.ModTime()) > opts.IgnoreOlder {
				continue
			}
			if _, dup := seen[absPath]; dup {
				continue
			}
			seen[absPath] = struct{}{}
			matched = append(matched, ActiveMatchedFile{
				Path:           absPath,
				TailFiles:      opts.TailFiles,
				StartModeKnown: startModeKnown,
			})
		}
	}
	return matched, startModeKnown, nil
}

func mergeActiveMatchedFile(existing, incoming ActiveMatchedFile) ActiveMatchedFile {
	if !existing.StartModeKnown || !incoming.StartModeKnown {
		existing.StartModeKnown = false
		return existing
	}
	existing.TailFiles = existing.TailFiles && incoming.TailFiles
	return existing
}
