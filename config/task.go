// Tencent is pleased to support the open source community by making bkunifylogbeat 蓝鲸日志采集器 available.
//
// Copyright (C) 2021 THL A29 Limited, a Tencent company.  All rights reserved.
//
// bkunifylogbeat 蓝鲸日志采集器 is licensed under the MIT License.
//
// License for bkunifylogbeat 蓝鲸日志采集器:
// --------------------------------------------------------------------
// Permission is hereby granted, free of charge, to any person obtaining a copy of this software and associated
// documentation files (the "Software"), to deal in the Software without restriction, including without limitation
// the rights to use, copy, modify, merge, publish, distribute, sublicense, and/or sell copies of the Software,
// and to permit persons to whom the Software is furnished to do so, subject to the following conditions:
//
// The above copyright notice and this permission notice shall be included in all copies or substantial
// portions of the Software.
//
// THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR IMPLIED, INCLUDING BUT NOT
// LIMITED TO THE WARRANTIES OF MERCHANTABILITY, FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN
// NO EVENT SHALL THE AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER LIABILITY,
// WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM, OUT OF OR IN CONNECTION WITH THE
// SOFTWARE OR THE USE OR OTHER DEALINGS IN THE SOFTWARE.

package config

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/libgse/beat"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/libgse/logp"
	"github.com/elastic/beats/libbeat/common"
	"github.com/elastic/beats/libbeat/processors"

	"github.com/TencentBlueKing/bkunifylogbeat/utils"
)

// ConditionConfig : 用于条件表达式，目前支持=、!=、eq、neq、include、exclude、regex、nregex
type ConditionConfig struct {
	Index   int    `config:"index"`
	Key     string `config:"key"`
	Op      string `config:"op"`
	matcher MatchFunc
}

func (c *ConditionConfig) GetMatcher() MatchFunc {
	return c.matcher
}

// FilterConfig line filter config
type FilterConfig struct {
	Conditions []ConditionConfig `config:"conditions"`
}

// Mount 挂载配置
type Mount struct {
	HostPath      string `config:"host_path"`
	ContainerPath string `config:"container_path"`
}

// ConditionSortByIndex condition配置
type ConditionSortByIndex []ConditionConfig

// Len is the number of elements in the collection.
func (a ConditionSortByIndex) Len() int { return len(a) }

// Swap swaps the elements with indexes i and j.
func (a ConditionSortByIndex) Swap(i, j int) { a[i], a[j] = a[j], a[i] }

// Less compare
func (a ConditionSortByIndex) Less(i, j int) bool { return a[i].Index < a[j].Index }

type ProcessorConfig struct {
	Processors processors.PluginConfig `config:"processors"`
}

type FiltersConfig struct {
	Delimiter string         `config:"delimiter"`
	Filters   []FilterConfig `config:"filters"`
	HasFilter bool
}

const (
	DefaultDeduplicationWindow       = 5 * time.Second
	DefaultDeduplicationMaxKeys      = 8192
	DefaultDeduplicationMaxTotalKeys = 65536
)

// FieldExtraction defines a regular expression whose named capture groups are
// serialized into the event data field as a JSON object.
type FieldExtraction struct {
	Pattern       string         `config:"pattern"`
	Deduplication *Deduplication `config:"deduplication"`
}

// FieldExtractionConfig is kept separate so it can be removed from the input
// node identity after it has participated in the filter and processor node identities.
type FieldExtractionConfig struct {
	FieldExtraction *FieldExtraction `config:"field_extraction"`

	fieldExtractionRegexp       *regexp.Regexp
	fieldExtractionCaptureNames []string
}

// Deduplication bounds duplicate suppression for each processing branch. The
// per-source limit applies to one map generation; MaxTotalKeys bounds all map
// generations and sources in the branch together.
type Deduplication struct {
	Enabled      *bool         `config:"enabled"`
	Window       time.Duration `config:"window"`
	MaxKeys      int           `config:"max_keys"`
	MaxTotalKeys int           `config:"max_total_keys"`
}

func (c *TaskConfig) FieldExtractionRegexp() *regexp.Regexp {
	return c.fieldExtractionRegexp
}

func (c *TaskConfig) FieldExtractionCaptureNames() []string {
	return c.fieldExtractionCaptureNames
}

// EnabledDeduplication returns the validated deduplication configuration only
// when duplicate suppression is explicitly enabled.
func (c *TaskConfig) EnabledDeduplication() *Deduplication {
	if c.FieldExtraction == nil || c.FieldExtraction.Deduplication == nil {
		return nil
	}
	deduplication := c.FieldExtraction.Deduplication
	if deduplication.Enabled == nil || !*deduplication.Enabled {
		return nil
	}
	return deduplication
}

type SenderConfig struct {
	CanPackage   bool `config:"package"`
	PackageCount int  `config:"package_count"`

	// meta
	ExtMeta      map[string]interface{} `config:"ext_meta"`
	ExtMetaFiles []string               `config:"ext_meta_files"`
	ExtMetaEnv   map[string]string      `config:"ext_meta_env"`

	// Output
	RemovePathPrefix string `config:"remove_path_prefix"` // 去除路径前缀
	OutputFormat     string `config:"output_format"`      // 输出格式，为了兼容老版采集器的输出格式
}

type MountConfig struct {
	RootFs         string            `config:"root_fs"` // 根目录文件系统
	Mounts         []Mount           `config:"mounts"`  // 挂载路径信息
	MountMap       map[string]string // 挂载路径映射
	MountHostPaths []string          // 挂载主机排序列表
}

func metaKeyToField(key string) string {
	metaKey := strings.ReplaceAll(key, "/", "_")
	metaKey = strings.ReplaceAll(metaKey, ".", "_")
	return strings.ReplaceAll(metaKey, "-", "_")
}

func loadMetaFile(p string) map[string]string {
	b, err := os.ReadFile(p)
	if err != nil {
		return nil
	}

	meta := make(map[string]string)
	scanner := bufio.NewScanner(bytes.NewBuffer(b))
	for scanner.Scan() {
		line := scanner.Text()
		parts := strings.SplitN(line, "=", 2)
		if len(parts) != 2 {
			continue
		}

		v := strings.Trim(strings.TrimSpace(parts[1]), `"`)
		k := metaKeyToField(strings.TrimSpace(parts[0]))
		meta[k] = v
	}
	return meta
}

func (c SenderConfig) GetExtMeta() map[string]interface{} {
	ext := make(map[string]interface{})
	for k, v := range c.ExtMeta {
		ext[k] = v
	}

	for _, f := range c.ExtMetaFiles {
		for k, v := range loadMetaFile(f) {
			ext[k] = v
		}
	}

	for newKey, env := range c.ExtMetaEnv {
		ext[newKey] = os.Getenv(env)
	}

	return ext
}

// TaskConfig 采集任务配置
type TaskConfig struct {
	ID     string
	Type   string   `config:"type"`
	DataID int      `config:"dataid"`
	Paths  []string `config:"paths"`

	ProcessorConfig       `config:",inline"`
	FiltersConfig         `config:",inline"`
	FieldExtractionConfig `config:",inline"`
	SenderConfig          `config:",inline"`
	MountConfig           `config:",inline"`

	ext map[string]interface{}

	// 用来标识配置的唯一性
	InputID     string
	FilterID    string
	ProcessorID string
	SenderID    string

	IsContainerStd    bool `config:"is_container_std"`     // 是否为容器标准输出日志(docker)
	IsCRIContainerStd bool `config:"is_cri_container_std"` // 是否为容器标准输出日志(CRI)

	Output common.ConfigNamespace `config:"output"`

	RawConfig *beat.Config

	// SourceSlot tracks which main/secondary config slot produced this task (never hashes into ID).
	SourceSlot string
}

func (c *TaskConfig) GetExtMeta() map[string]interface{} {
	return c.ext
}

// NewTaskConfig 创建采集任务配置
func NewTaskConfig(beatConfig Config, rawConfig *beat.Config) (*TaskConfig, error) {
	config := &TaskConfig{
		Type:   "log",
		DataID: 0,
		SenderConfig: SenderConfig{
			CanPackage:   true,
			PackageCount: 10,
			ExtMeta:      nil,
			OutputFormat: "v2",
		},
	}

	// TODO 这里需要改造成通用逻辑
	rawConfig.SetString("file_identifier", -1, beatConfig.FileIdentifier)
	// State is stored in one node-wide registry and inputs with the same source
	// are intentionally shared across data IDs. A task-scoped grace value would
	// split the shared input identity and let different inputs race to update the
	// same state, so only the main configuration is authoritative.
	_, _ = rawConfig.Remove("clean_removed_grace", -1)

	err := rawConfig.Unpack(&config)
	if err != nil {
		return nil, fmt.Errorf("error parsing raw config => %v", err)
	}
	if config.DataID == 0 {
		return nil, fmt.Errorf("error creating task, DataID cannot be empty")
	}
	if config.Type == "log" && beatConfig.Registry.StateGrace > 0 {
		rawConfig.SetString("clean_removed_grace", -1, beatConfig.Registry.StateGrace.String())
	}

	if err := config.initFieldExtractionAndDeduplication(); err != nil {
		return nil, err
	}

	config.RawConfig, err = initTaskConfig(config.Type, rawConfig)
	if err != nil {
		return nil, fmt.Errorf("error init config: %v", err)
	}

	// Filter
	config.HasFilter = false
	if len(config.Delimiter) == 1 {
		for _, f := range config.Filters {
			// op must be "=" or "!=" or "include" or "exclude" or "eq" or "neq" or "regex" or "nregex"
			for i, condition := range f.Conditions {

				// 兼容旧数据 历史数据的字符串匹配包含 op 固定为 '='
				if condition.Index <= 0 && condition.Op == opEqual {
					condition.Op = opInclude
				}

				// 初始化条件匹配方法 Matcher
				matcher, err := getOperationFunc(condition.Op, condition.Key)

				if err != nil {
					return nil, fmt.Errorf("condition [%+v] init matcher error: %s", condition, err.Error())
				}

				condition.matcher = matcher

				// 重新赋值 condition
				f.Conditions[i] = condition
			}
			config.HasFilter = true
		}
	}

	// sort conditions
	if config.HasFilter {
		for _, f := range config.Filters {
			sort.Sort(ConditionSortByIndex(f.Conditions))
		}
	}

	// 提取 hostPaths 并创建一个映射到 containerPath 的映射
	hostPaths := make([]string, 0, len(config.Mounts))
	mountMap := make(map[string]string, len(config.Mounts))
	for _, mount := range config.Mounts {
		hostPaths = append(hostPaths, mount.HostPath)
		mountMap[mount.HostPath] = mount.ContainerPath
	}

	// 按照container path层级的数量排序host path，层级越多的路径会越先处理
	sort.Slice(hostPaths, func(i, j int) bool {
		return strings.Count(mountMap[hostPaths[i]], string(filepath.Separator)) > strings.Count(mountMap[hostPaths[j]], string(filepath.Separator))
	})

	config.MountHostPaths = hostPaths
	config.MountMap = mountMap

	// 根据任务配置获取hash值
	err, config.ID = utils.HashRawConfig(config.RawConfig)
	if err != nil {
		return nil, err
	}
	config.ID = fmt.Sprintf("%d_%s", config.DataID, config.ID)

	initIDWithConfig(config)

	config.ext = config.SenderConfig.GetExtMeta() // 加载 extmeta
	return config, nil
}

func initIDWithConfig(config *TaskConfig) {
	var (
		hashVal    string
		copyConfig *common.Config
	)
	copyConfig, _ = common.NewConfigFrom(config.RawConfig)

	// Enabled deduplication state belongs to one complete task configuration.
	// Sender keeps dataid, Processor and Filter use TaskID, while Input remains
	// shareable. Extraction-only and disabled deduplication retain legacy sharing.
	isolateDeduplication := config.EnabledDeduplication() != nil
	if !isolateDeduplication {
		RemoveFields(copyConfig, map[string]interface{}{"dataid": config.DataID})
	}
	_, hashVal = utils.HashRawConfig(copyConfig)
	config.SenderID = fmt.Sprintf("sender-%s", hashVal)

	RemoveFields(copyConfig, config.SenderConfig)
	_, hashVal = utils.HashRawConfig(copyConfig)
	config.ProcessorID = fmt.Sprintf("processor-%s", hashVal)
	if isolateDeduplication {
		config.ProcessorID = fmt.Sprintf("processor-task-%s", config.ID)
	}

	RemoveFields(copyConfig, config.ProcessorConfig)
	RemoveFields(copyConfig, map[string]interface{}{"filters": config.Filters})
	if isolateDeduplication {
		RemoveFields(copyConfig, map[string]interface{}{"dataid": config.DataID})
	}
	_, hashVal = utils.HashRawConfig(copyConfig)
	config.FilterID = fmt.Sprintf("filter-%s", hashVal)
	if isolateDeduplication {
		config.FilterID = fmt.Sprintf("filter-task-%s", config.ID)
	}

	RemoveFields(copyConfig, config.FiltersConfig)
	RemoveFields(copyConfig, config.FieldExtractionConfig)
	_, hashVal = utils.HashRawConfig(copyConfig)
	config.InputID = fmt.Sprintf("input-%s", hashVal)
}

func (c *TaskConfig) initFieldExtractionAndDeduplication() error {
	if c.FieldExtraction != nil {
		if c.OutputFormat != "v2" && c.OutputFormat != "default" {
			return fmt.Errorf("field_extraction requires output_format v2")
		}
		if c.FieldExtraction.Pattern == "" {
			return fmt.Errorf("field_extraction.pattern cannot be empty")
		}

		re, err := regexp.Compile(c.FieldExtraction.Pattern)
		if err != nil {
			return fmt.Errorf("compile field_extraction.pattern: %w", err)
		}

		seenNames := make(map[string]struct{})
		for index, name := range re.SubexpNames() {
			if index == 0 {
				continue
			}
			if name == "" {
				return fmt.Errorf("field_extraction.pattern requires every capture group to be named")
			}
			if _, ok := seenNames[name]; ok {
				return fmt.Errorf("field_extraction.pattern contains duplicate capture name %q", name)
			}
			seenNames[name] = struct{}{}
			c.fieldExtractionCaptureNames = append(c.fieldExtractionCaptureNames, name)
		}
		if len(c.fieldExtractionCaptureNames) == 0 {
			return fmt.Errorf("field_extraction.pattern must contain at least one named capture group")
		}
		c.fieldExtractionRegexp = re
	}

	if c.FieldExtraction == nil || c.FieldExtraction.Deduplication == nil {
		return nil
	}
	deduplication := c.FieldExtraction.Deduplication
	if deduplication.Enabled == nil {
		return fmt.Errorf("field_extraction.deduplication.enabled is required")
	}
	if !*deduplication.Enabled {
		return nil
	}

	if deduplication.Window == 0 {
		deduplication.Window = DefaultDeduplicationWindow
	}
	if deduplication.MaxKeys == 0 {
		deduplication.MaxKeys = DefaultDeduplicationMaxKeys
	}
	if deduplication.MaxTotalKeys == 0 {
		deduplication.MaxTotalKeys = DefaultDeduplicationMaxTotalKeys
	}
	if deduplication.Window <= 0 {
		return fmt.Errorf("field_extraction.deduplication.window must be greater than zero")
	}
	if deduplication.MaxKeys < 1 {
		return fmt.Errorf("field_extraction.deduplication.max_keys must be greater than zero")
	}
	if deduplication.MaxTotalKeys < 1 {
		return fmt.Errorf("field_extraction.deduplication.max_total_keys must be greater than zero")
	}
	return nil
}

func RemoveFields(config *common.Config, from interface{}) {
	removeConfig, _ := common.NewConfigFrom(from)
	for _, fieldName := range removeConfig.GetFields() {
		_, _ = config.Remove(fieldName, -1)
	}
}

// Same 用于采集器reload时，比较同一dataid的任务是否有做调整
func (sourceConfig *TaskConfig) Same(targetConfig *TaskConfig) bool {
	return sourceConfig.ID == targetConfig.ID
}

// loadTasks 从主配置中直接加载任务
func loadTasks(config Config, strict bool) (map[string]*TaskConfig, error) {
	tasks := make(map[string]*TaskConfig)
	for i, c := range config.Tasks {
		cfg, err := common.NewConfigFrom(c)
		if err != nil {
			if strict {
				return nil, fmt.Errorf("task %d: invalid configuration: %w", i, err)
			}
			continue
		}
		task, err := NewTaskConfig(config, cfg)
		if err != nil {
			if strict {
				return nil, fmt.Errorf("task %d: %w", i, err)
			}
			logp.L.Errorf("load task failed: %v", err)
			continue
		}

		task.SourceSlot = fmt.Sprintf("main#%d", i)
		tasks[task.ID] = task
	}
	return tasks, nil
}

// GetTasks preserves normal-mode per-task error tolerance.
func GetTasks(config Config) map[string]*TaskConfig {
	tasks, _ := getTasks(config, false)
	return tasks
}

// GetTasksStrict returns task configuration errors for the direct-read preview
// path. An empty configuration is not itself an error: an ordinary -T run may
// intentionally wait for external shutdown, so callers decide whether a
// zero-task configuration is a valid preview.
func GetTasksStrict(config Config) (map[string]*TaskConfig, error) {
	return getTasks(config, true)
}

func getTasks(config Config, strict bool) (map[string]*TaskConfig, error) {
	tasks := make(map[string]*TaskConfig)

	for _, v := range config.SecConfigs {
		pattern := v.Path + "/" + v.Pattern
		matches, err := filepath.Glob(pattern)
		if err != nil {
			if strict {
				return nil, fmt.Errorf("secondary config pattern %s: %w", pattern, err)
			}
			logp.L.Errorf("secondary config pattern %s format error with msg: %v", pattern, err)
			continue
		}
		if len(matches) == 0 {
			logp.L.Warnf("No config file found with pattern %s.", pattern)
			continue
		}
		for _, path := range matches {
			logp.L.Debugf("logbeat", "found secondary config file: %s", path)
			// load secondary config
			secConfRaw, err := beat.LoadFile(path)
			if err != nil {
				if strict {
					return nil, fmt.Errorf("secondary config file %s: %w", path, err)
				}
				logp.L.Errorf("secondary config file %s format error with msg: %v", path, err)
				continue
			}
			// get local configs
			localConfigsRaw, err := secConfRaw.Child("local", -1)
			if err != nil {
				if strict {
					return nil, fmt.Errorf("secondary config file %s: local: %w", path, err)
				}
				logp.L.Errorf("Error reading config file: %v", err)
				continue
			}
			n, err := localConfigsRaw.CountField("")
			if err != nil {
				if strict {
					return nil, fmt.Errorf("secondary config file %s: local count: %w", path, err)
				}
				logp.L.Errorf("Error reading config file: %v", err)
				continue
			}
			for i := 0; i < n; i++ {
				localConfigRaw, err := localConfigsRaw.Child("", i)
				if err != nil {
					if strict {
						return nil, fmt.Errorf("secondary config file %s: task %d: %w", path, i, err)
					}
					logp.L.Errorf("Error reading config file: %v", err)
					continue
				}
				task, err := NewTaskConfig(config, localConfigRaw)
				if err != nil {
					if strict {
						return nil, fmt.Errorf("secondary config file %s: task %d: %w", path, i, err)
					}
					logp.L.Errorf("Error reading config file: %v", err)
					continue
				}
				task.SourceSlot = fmt.Sprintf("sec:%s#%d", filepath.Clean(path), i)
				tasks[task.ID] = task
			}
		}
	}

	// 合并主配置内容
	localTasks, err := loadTasks(config, strict)
	if err != nil {
		return nil, err
	}
	for k, v := range localTasks {
		tasks[k] = v
	}

	return tasks, nil
}

// initTaskConfig: 任务配置初始化
func initTaskConfig(inputType string, rawConfig *beat.Config) (*beat.Config, error) {
	f, exist := registry[inputType]
	if !exist {
		return rawConfig, nil
	}
	return f(rawConfig)
}

// CreateTaskConfig 根据字典生成任务配置
func CreateTaskConfig(vars map[string]interface{}) (*TaskConfig, error) {
	rawConfig, err := common.NewConfigFrom(vars)
	if err != nil {
		return nil, err
	}
	config, err := NewTaskConfig(Config{}, rawConfig)
	if err != nil {
		return nil, err
	}
	return config, nil
}
