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
	"sort"
	"strings"

	commonfile "github.com/elastic/beats/libbeat/common/file"

	cfg "github.com/TencentBlueKing/bkunifylogbeat/config"
)

func validateReliableTasks(mainCfg cfg.Config, tasks map[string]*cfg.TaskConfig) error {
	if mainCfg.FileIdentifier != "inode" {
		return fmt.Errorf("reliable mode requires bkunifylogbeat.file_identifier=inode, got %q", mainCfg.FileIdentifier)
	}

	taskIDs := make([]string, 0, len(tasks))
	for taskID := range tasks {
		taskIDs = append(taskIDs, taskID)
	}
	sort.Strings(taskIDs)

	seenInputs := make(map[string]string, len(taskIDs))
	seenInodes := make(map[string]string)

	for _, taskID := range taskIDs {
		tc := tasks[taskID]
		if tc == nil {
			continue
		}
		if tc.Output.Name() != "" {
			return fmt.Errorf("reliable mode forbids custom task output %q on task %s", tc.Output.Name(), taskID)
		}
		if prevID, dup := seenInputs[tc.InputID]; dup {
			return fmt.Errorf("reliable mode forbids shared inputID %s between tasks %s and %s", tc.InputID, prevID, taskID)
		}
		seenInputs[tc.InputID] = taskID

		for _, pattern := range tc.Paths {
			matches, err := filepath.Glob(pattern)
			if err != nil {
				continue
			}
			for _, match := range matches {
				info, statErr := os.Stat(match)
				if statErr != nil || info.IsDir() {
					continue
				}
				osID := commonfile.GetOSState(info).String()
				if osID == "" {
					continue
				}
				if prevID, dup := seenInodes[osID]; dup && prevID != taskID {
					return fmt.Errorf(
						"reliable mode forbids overlapping file %s (inode %s) between tasks %s and %s",
						match, osID, prevID, taskID,
					)
				}
				seenInodes[osID] = taskID
			}
		}
	}

	for i := 0; i < len(taskIDs); i++ {
		for j := i + 1; j < len(taskIDs); j++ {
			a, b := tasks[taskIDs[i]], tasks[taskIDs[j]]
			if tasksMayOverlap(a, b) {
				return fmt.Errorf("reliable mode forbids overlapping path patterns between tasks %s and %s", a.ID, b.ID)
			}
		}
	}

	return nil
}

func tasksMayOverlap(a, b *cfg.TaskConfig) bool {
	if a == nil || b == nil {
		return false
	}
	for _, pa := range a.Paths {
		for _, pb := range b.Paths {
			if patternsMayOverlap(pa, pb) {
				return true
			}
		}
	}
	return false
}

func patternsMayOverlap(p1, p2 string) bool {
	c1 := filepath.Clean(p1)
	c2 := filepath.Clean(p2)
	if c1 == "" || c2 == "" {
		return false
	}
	if c1 == c2 {
		return true
	}

	g1 := hasGlobMeta(c1)
	g2 := hasGlobMeta(c2)

	switch {
	case !g1 && !g2:
		return false
	case !g1 && g2:
		return concreteMatchesGlob(c1, c2)
	case g1 && !g2:
		return concreteMatchesGlob(c2, c1)
	default:
		// Both contain globs: conservatively treat globs with overlapping static
		// directory prefixes as potentially intersecting.
		d1 := globStaticDir(c1)
		d2 := globStaticDir(c2)
		return d1 == d2 || isSubPath(d1, d2) || isSubPath(d2, d1)
	}
}

func hasGlobMeta(path string) bool {
	return strings.ContainsAny(path, "*?[")
}

func concreteMatchesGlob(concrete, globPat string) bool {
	if matched, err := filepath.Match(globPat, concrete); err == nil && matched {
		return true
	}
	if idx := strings.Index(globPat, "**"); idx >= 0 {
		prefix := filepath.Clean(strings.TrimSuffix(globPat[:idx], string(filepath.Separator)))
		if prefix == "." || prefix == "" || concrete == prefix || isSubPath(concrete, prefix) {
			return true
		}
	}
	if hasGlobMeta(filepath.Dir(globPat)) {
		prefix := globStaticDir(globPat)
		if prefix != "" && (concrete == prefix || isSubPath(concrete, prefix)) {
			return true
		}
	}
	return false
}

func globStaticDir(pattern string) string {
	idx := strings.IndexAny(pattern, "*?[")
	if idx < 0 {
		return filepath.Dir(filepath.Clean(pattern))
	}
	prefix := pattern[:idx]
	if prefix == "" {
		return "."
	}
	return filepath.Dir(filepath.Clean(prefix + "x"))
}

func isSubPath(child, parent string) bool {
	if parent == "." || parent == "" {
		return child != ""
	}
	if parent == string(filepath.Separator) {
		return strings.HasPrefix(child, parent)
	}
	return strings.HasPrefix(child, parent+string(filepath.Separator))
}
