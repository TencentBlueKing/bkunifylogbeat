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
	"sync"
	"time"

	"github.com/elastic/beats/filebeat/channel"
	filebeatinput "github.com/elastic/beats/filebeat/input"
	"github.com/elastic/beats/filebeat/util"
	"github.com/elastic/beats/libbeat/common"
	commonfile "github.com/elastic/beats/libbeat/common/file"
	"github.com/elastic/beats/libbeat/common/match"
	"github.com/elastic/beats/libbeat/reader/multiline"

	cfg "github.com/TencentBlueKing/bkunifylogbeat/config"
)

type dryRunOutlet struct {
	done chan struct{}
	once sync.Once
}

func (o *dryRunOutlet) Close() error {
	o.once.Do(func() { close(o.done) })
	return nil
}

func (o *dryRunOutlet) Done() <-chan struct{} {
	return o.done
}

func (o *dryRunOutlet) OnEvent(*util.Data) bool {
	return true
}

func dryRunConnector(*common.Config, *common.MapStrPointer) (channel.Outleter, error) {
	return &dryRunOutlet{done: make(chan struct{})}, nil
}

type logRuntimePrecheck struct {
	Paths         []string          `config:"paths"`
	ExcludeLines  []match.Matcher   `config:"exclude_lines"`
	IncludeLines  []match.Matcher   `config:"include_lines"`
	ExcludeFiles  []match.Matcher   `config:"exclude_files"`
	Multiline     *multiline.Config `config:"multiline"`
	CleanInactive time.Duration     `config:"clean_inactive"`
	IgnoreOlder   time.Duration     `config:"ignore_older"`
	ScanFrequency time.Duration     `config:"scan_frequency" validate:"min=0,nonzero"`
}

func prevalidateTaskRuntimeConfig(tc *cfg.TaskConfig) error {
	if tc == nil || tc.RawConfig == nil {
		return nil
	}
	inputType := tc.Type
	if inputType == "" {
		inputType = "log"
	}
	if inputType != "log" && inputType != "docker" {
		return nil
	}

	pre := logRuntimePrecheck{
		ScanFrequency: 10 * time.Second,
	}
	if err := tc.RawConfig.Unpack(&pre); err != nil {
		return fmt.Errorf("invalid input config for task %s: %w", tc.ID, err)
	}
	if inputType == "log" && len(pre.Paths) == 0 {
		return fmt.Errorf("invalid input config for task %s: no paths defined", tc.ID)
	}
	if pre.CleanInactive != 0 && pre.IgnoreOlder == 0 {
		return fmt.Errorf("invalid input config for task %s: ignore_older must be enabled when clean_inactive is used", tc.ID)
	}

	// 复用 Beats 真实 Input 工厂校验二级配置（如 max_bytes: 0、backoff、multiline/json 组合与 recursive_glob），
	// 在停用旧任务前暴露全部构造期配置错误；传入拷贝配置且立即关闭，不打开文件也不改写全局状态。
	factory, err := filebeatinput.GetFactory(inputType)
	if err != nil {
		return fmt.Errorf("invalid input config for task %s: %w", tc.ID, err)
	}
	rawCopy, err := common.NewConfigFrom(tc.RawConfig)
	if err != nil {
		return fmt.Errorf("invalid input config for task %s: %w", tc.ID, err)
	}
	done := make(chan struct{})
	ipt, err := factory(rawCopy, dryRunConnector, filebeatinput.Context{
		Done:     done,
		BeatDone: done,
	})
	close(done)
	if err != nil {
		return fmt.Errorf("invalid input config for task %s: %w", tc.ID, err)
	}
	if ipt != nil {
		ipt.Stop()
	}
	return nil
}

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
		if err := prevalidateTaskRuntimeConfig(tc); err != nil {
			return err
		}
		if prevID, dup := seenInputs[tc.InputID]; dup {
			return fmt.Errorf("reliable mode forbids shared inputID %s between tasks %s and %s", tc.InputID, prevID, taskID)
		}
		seenInputs[tc.InputID] = taskID

		matchedFiles, _, matchErr := matchTaskFiles(tc, false)
		if matchErr != nil {
			return fmt.Errorf("match files for task %s: %w", taskID, matchErr)
		}
		for _, af := range matchedFiles {
			info, statErr := os.Stat(af.Path)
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
					af.Path, osID, prevID, taskID,
				)
			}
			seenInodes[osID] = taskID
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
		if disjointSameFixedDirGlobs(c1, c2) {
			return false
		}
		// Both contain globs: conservatively treat globs with overlapping static
		// directory prefixes as potentially intersecting.
		d1 := globStaticDir(c1)
		d2 := globStaticDir(c2)
		return d1 == d2 || isSubPath(d1, d2) || isSubPath(d2, d1)
	}
}

// disjointSameFixedDirGlobs reports whether two glob patterns share the exact same
// non-glob directory and have non-empty, mutually non-prefix literal basename prefixes
// (e.g. access*.log vs error*.log). Such patterns cannot match the same file name.
func disjointSameFixedDirGlobs(p1, p2 string) bool {
	d1 := filepath.Dir(p1)
	d2 := filepath.Dir(p2)
	if d1 != d2 || hasGlobMeta(d1) || hasGlobMeta(d2) {
		return false
	}
	pre1 := literalPrefixBeforeGlob(filepath.Base(p1))
	pre2 := literalPrefixBeforeGlob(filepath.Base(p2))
	if pre1 == "" || pre2 == "" {
		return false
	}
	return !strings.HasPrefix(pre1, pre2) && !strings.HasPrefix(pre2, pre1)
}

func literalPrefixBeforeGlob(name string) string {
	idx := strings.IndexAny(name, "*?[")
	if idx < 0 {
		return name
	}
	return name[:idx]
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
