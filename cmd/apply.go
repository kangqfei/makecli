/**
 * [INPUT]: 依赖 cmd/client（newClientFromProfile）、cmd/app_variable（validVariable/saveAppVariable）、internal/api（Client/ErrNotFound/CreateApp/UpdateApp/CreateEntity/GetApp/GetEntity/UpdateEntity/GetRelation/CreateRelation/UpdateRelation/Field/EntityProperties/UniqueConstraint/RelationProperties/RelationEnd）、errors、fmt、io、io/fs、maps、math、os、path/filepath、slices、strings、gopkg.in/yaml.v3、github.com/spf13/cobra
 * [OUTPUT]: newApplyCmd、ResourceManifest（SourcePath 只用于本地相对路径）、共享清单加载（diff 可选择保留精确字段数值）与 App/Entity/Relation 应用；Agent 清单由 agent_manifest 编排
 * [POS]: cmd 模块的顶层 apply 命令，从 YAML 文件/目录批量应用资源（create-or-update 语义），按 Key 标识资源，Name 仅为展示名；App vars 同步 Beta runtime，requiredSecrets 保存于 Meta；存在性判定依赖 api.ErrNotFound，瞬时/传输错误不会被误判为"不存在"；目录扫描经 filepath.WalkDir 递归，--max-depth 控制层级（1=当前目录/2=含子目录默认/0=不限），隐藏文件与隐藏子目录跳过
 * [PROTOCOL]: 变更时更新此头部，然后检查 AGENTS.md
 */

package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/qfeius/makecli/internal/api"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

// ---------------------------------- 命令定义 ----------------------------------

func newApplyCmd() *cobra.Command { return manifestOptions{}.applyCmd() }

func (o manifestOptions) applyCmd() *cobra.Command {
	var path string
	var maxDepth int

	cmd := &cobra.Command{
		Use:   "apply -f <path>",
		Short: "Apply resources from YAML file or directory",
		Long: `Apply resources defined in YAML files or directories.
Creates or updates App, Entity, Relation, AgentSkill and Agent resources in that order.
Agent resources target Beta only. Preview new agents, pending Skill bindings, and
additions depending on a prior removal at the 32-binding limit locally; other existing
mutations and Skill packages are previewed on the server. App properties.vars are
saved as Beta runtime variables; requiredSecrets declares secret names in App
metadata. Saving variables does not trigger a deployment or delete omitted keys.
Make.AgentSkill accepts either properties.path or properties.url (public GitHub full
directory). Set properties.expectedManifestDigest to the reviewed diff candidateDigest.`,
		Example: `  makecli apply -f app.yaml
  makecli apply -f ./configs/`,
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return o.runApply(cmd.Context(), path, maxDepth)
		},
	}

	cmd.Flags().StringVarP(&path, "file", "f", "", "path to YAML file or directory (required)")
	cmd.Flags().StringVar(&o.lockFile, "lock-file", "", "override .make/agent-skills.lock.json")
	cmd.Flags().BoolVar(&o.dryRun, "dry-run", false, "preview Make.Agent and Make.AgentSkill only, without saving")
	cmd.Flags().IntVar(&maxDepth, "max-depth", 2, "directory recursion depth (1=top level, 2=+subdirs, 0=unlimited)")
	_ = cmd.MarkFlagRequired("file")
	return cmd
}

// ---------------------------------- 执行函数 ----------------------------------

func runAppApply(path string, maxDepth int) error {
	return manifestOptions{}.runApply(context.Background(), path, maxDepth)
}

func (o manifestOptions) runApply(ctx context.Context, path string, maxDepth int) error {
	if maxDepth < 0 {
		return fmt.Errorf("--max-depth 不能为负数（0=递归全部，1=当前目录，2=含子目录）")
	}

	// 保留旧 apply 的凭据错误优先级。预检先报告不支持的清单类型。
	client, endpoint, clientErr := profileClient()
	if clientErr != nil && !o.dryRun {
		return clientErr
	}
	resources, err := loadResourceManifests(path, maxDepth)
	if err != nil {
		return err
	}
	if len(resources) == 0 {
		return fmt.Errorf("no objects passed to apply")
	}
	legacy, batch, err := prepareAgentBatch(resources, path, o.lockFile, o.dryRun)
	if err != nil {
		return err
	}
	if clientErr != nil {
		return clientErr
	}
	if o.afterValidation != nil {
		o.afterValidation("apply")
	}
	if len(legacy) > 0 {
		variableClient, err := newClientFromProfile(api.WithAppRole(api.RoleBeta))
		if err != nil {
			return err
		}
		if err := applyResources(legacy, client, variableClient); err != nil {
			return err
		}
	}
	if batch != nil {
		if err := batch.reconcile(ctx, client, endpoint, nil, o.dryRun); err != nil {
			return err
		}
	}
	if o.dryRun {
		fmt.Printf("Dry run: %d resources planned, no changes saved\n", len(resources))
		return nil
	}

	fmt.Printf("Applied %d resources successfully\n", len(resources))
	return nil
}

// ---------------------------------- 资源清单 ----------------------------------

// ResourceManifest YAML 资源清单的通用结构
// Key 是英文标识符（创建后不可改），Name 是用户可见展示名（支持中文）
// AppKey 用于引用所属 App。SourcePath 不属于 DSL 或 API。
type ResourceManifest struct {
	Key        string         `yaml:"key"`
	Name       string         `yaml:"name"`
	Type       string         `yaml:"type"`
	AppKey     string         `yaml:"appKey,omitempty"`
	Meta       map[string]any `yaml:"meta"`
	Properties map[string]any `yaml:"properties"`
	SourcePath string         `yaml:"-" json:"-"`
}

var recognizedManifestExtensions = []string{".yaml", ".yml"}

// ---------------------------------- YAML 解析 ----------------------------------

// manifestTransform 在共享的文件和目录解析路径上提供只作用于调用方的清单处理。
type manifestTransform func(*yaml.Node, *ResourceManifest) error

func loadResourceManifests(path string, maxDepth int, transforms ...manifestTransform) ([]ResourceManifest, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("路径不存在: %w", err)
	}
	if info.IsDir() {
		return loadManifestsFromDir(path, maxDepth, transforms...)
	}
	return loadManifestsFromFile(path, transforms...)
}

// loadManifestsFromFile 从文件加载多文档 YAML
func loadManifestsFromFile(path string, transforms ...manifestTransform) ([]ResourceManifest, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取文件失败: %w", err)
	}

	var manifests []ResourceManifest
	decoder := yaml.NewDecoder(strings.NewReader(string(data)))
	for {
		var node yaml.Node
		if err := decoder.Decode(&node); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, fmt.Errorf("解析 YAML 失败: %w", err)
		}
		if node.Kind == 0 || (node.Kind == yaml.DocumentNode && (len(node.Content) == 0 || node.Content[0].Tag == "!!null")) {
			continue
		}
		if kind, ok := peekAgentManifestType(&node); ok {
			m, err := decodeAgentResourceManifest(&node, kind)
			if err != nil {
				return nil, err
			}
			m.SourcePath = path
			manifests = append(manifests, m)
			continue
		}
		var m ResourceManifest
		if err := node.Decode(&m); err != nil {
			return nil, fmt.Errorf("解析 YAML 失败: %w", err)
		}
		if isAgentManifest(m.Type) {
			return nil, fmt.Errorf("%s manifest must declare top-level type as a direct string without YAML merge keys, aliases, or non-string tags", m.Type)
		}
		// 跳过空文档
		if m.Key == "" || m.Type == "" {
			continue
		}
		for _, transform := range transforms {
			if err := transform(&node, &m); err != nil {
				return nil, fmt.Errorf("解析 %s %q 失败: %w", m.Type, m.Key, err)
			}
		}
		m.SourcePath = path
		manifests = append(manifests, m)
	}
	return manifests, nil
}

// loadManifestsFromDir 递归扫描目录加载 YAML 文件，maxDepth 控制层级：
// 1=仅当前目录，2=含直接子目录，N=向下 N 层，0=不限深度（递归整棵树）。
// 隐藏文件与隐藏子目录（.git / .idea 等）一律跳过，不下钻。
func loadManifestsFromDir(dir string, maxDepth int, transforms ...manifestTransform) ([]ResourceManifest, error) {
	depthLimit := maxDepth
	if depthLimit == 0 {
		depthLimit = math.MaxInt // 0 = 不限深度，一次性折叠成上界，热路径只剩单条比较
	}

	var manifests []ResourceManifest
	matchedFiles := 0

	walkErr := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return fmt.Errorf("读取目录失败: %w", err)
		}
		if entry.IsDir() {
			if path == dir {
				return nil // 根目录恒为第 1 层，永不因隐藏名或深度被剪
			}
			if strings.HasPrefix(entry.Name(), ".") {
				return fs.SkipDir // 不下钻隐藏目录（.git 等）
			}
			if subdirLevel(dir, path) > depthLimit {
				return fs.SkipDir // 超出深度整棵剪掉
			}
			return nil
		}
		if strings.HasPrefix(entry.Name(), ".") {
			return nil
		}
		if !slices.Contains(recognizedManifestExtensions, filepath.Ext(entry.Name())) {
			return nil
		}
		matchedFiles++
		ms, err := loadManifestsFromFile(path, transforms...)
		if err != nil {
			return fmt.Errorf("加载 %s 失败: %w", path, err)
		}
		manifests = append(manifests, ms...)
		return nil
	})
	if walkErr != nil {
		return nil, walkErr
	}
	if matchedFiles == 0 {
		return nil, fmt.Errorf(
			"error reading [%s]: recognized file extensions are [%s]",
			dir,
			strings.Join(recognizedManifestExtensions, " "),
		)
	}
	return manifests, nil
}

// subdirLevel 返回子目录相对根的层级：直接子目录=2，再深一层=3……
// 根目录（level 1）由调用方短路，不会进入此函数。
func subdirLevel(root, path string) int {
	rel, _ := filepath.Rel(root, path)
	return strings.Count(rel, string(filepath.Separator)) + 2
}

// ---------------------------------- 资源应用 ----------------------------------

// applyResources 按依赖顺序应用资源：Make.App → Make.Entity → Make.Relation
func applyResources(resources []ResourceManifest, client, variableClient *api.Client) error {
	// 按类型分组
	apps := []ResourceManifest{}
	entities := []ResourceManifest{}
	relations := []ResourceManifest{}
	for _, r := range resources {
		switch r.Type {
		case "Make.App":
			apps = append(apps, r)
		case "Make.Entity":
			entities = append(entities, r)
		case "Make.Relation":
			relations = append(relations, r)
		default:
			return fmt.Errorf("未知资源类型 '%s'（资源 '%s'），支持的类型: Make.App, Make.Entity, Make.Relation", r.Type, r.Key)
		}
	}

	// 先应用 App
	for _, app := range apps {
		action, err := applyApp(app, client, variableClient)
		if err != nil {
			return fmt.Errorf("应用 App '%s' 失败: %w", app.Key, err)
		}
		fmt.Printf("App '%s' %s\n", app.Key, action)
	}

	// 再应用 Entity
	for _, entity := range entities {
		action, err := applyEntity(entity, client)
		if err != nil {
			return fmt.Errorf("应用 Entity '%s' 失败: %w", entity.Key, err)
		}
		fmt.Printf("Entity '%s' %s\n", entity.Key, action)
	}

	// 最后应用 Relation
	for _, relation := range relations {
		action, err := applyRelation(relation, client)
		if err != nil {
			return fmt.Errorf("应用 Relation '%s' 失败: %w", relation.Key, err)
		}
		fmt.Printf("Relation '%s' %s\n", relation.Key, action)
	}

	return nil
}

// applyApp 先校验完整声明，再保存 App，最后逐项同步 Beta runtime 变量。
func applyApp(manifest ResourceManifest, client, variableClient *api.Client) (string, error) {
	if err := validResourceKey(manifest.Key); err != nil {
		return "", err
	}
	vars, err := appRuntimeVariables(manifest.Properties)
	if err != nil {
		return "", err
	}
	if err := validateRequiredSecrets(manifest.Properties, vars); err != nil {
		return "", err
	}
	properties := maps.Clone(manifest.Properties)
	delete(properties, "vars")
	action, err := saveAppManifest(manifest, properties, client)
	if err != nil {
		return "", err
	}
	for _, key := range slices.Sorted(maps.Keys(vars)) {
		if _, err := saveAppVariable(variableClient, manifest.Key, key, vars[key]); err != nil {
			return "", fmt.Errorf("properties.vars.%s: %w", key, err)
		}
		fmt.Printf("Variable '%s' saved (beta, runtime; applies on the next deployment)\n", key)
	}
	return action, nil
}

func saveAppManifest(manifest ResourceManifest, properties map[string]any, client *api.Client) (string, error) {
	_, err := client.GetApp(manifest.Key)
	name := defaultName(manifest.Name, manifest.Key)
	if err == nil {
		return "updated", client.UpdateApp(manifest.Key, name, properties)
	}
	if !errors.Is(err, api.ErrNotFound) {
		return "", err
	}
	return "created", client.CreateApp(manifest.Key, name, properties)
}

func appRuntimeVariables(properties map[string]any) (map[string]string, error) {
	raw, exists := properties["vars"]
	if !exists {
		return nil, nil
	}
	values, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("properties.vars must be a map of variable names to string values")
	}
	vars := make(map[string]string, len(values))
	for _, key := range slices.Sorted(maps.Keys(values)) {
		value, ok := values[key].(string)
		if !ok {
			return nil, fmt.Errorf("properties.vars.%s must be a string (quote numbers and booleans in YAML)", key)
		}
		if err := validVariable(key, value); err != nil {
			return nil, fmt.Errorf("properties.vars.%s: %w", key, err)
		}
		vars[key] = value
	}
	return vars, nil
}

func validateRequiredSecrets(properties map[string]any, vars map[string]string) error {
	raw, exists := properties["requiredSecrets"]
	if !exists {
		return nil
	}
	keys, ok := raw.([]any)
	if !ok {
		return fmt.Errorf("properties.requiredSecrets must be a list of secret names")
	}
	for i, rawKey := range keys {
		key, ok := rawKey.(string)
		if !ok {
			return fmt.Errorf("properties.requiredSecrets[%d] must be a secret name", i)
		}
		if err := validVariable(key, ""); err != nil {
			return fmt.Errorf("properties.requiredSecrets[%d]: %w", i, err)
		}
		if _, exists := vars[key]; exists {
			return fmt.Errorf("%q cannot appear in both properties.vars and properties.requiredSecrets", key)
		}
	}
	return nil
}

// applyEntity 从清单应用 Entity：不存在则创建，已存在则更新
func applyEntity(manifest ResourceManifest, client *api.Client) (string, error) {
	if manifest.AppKey == "" {
		return "", fmt.Errorf("entity 缺少 appKey 字段")
	}

	fieldsRaw, ok := manifest.Properties["fields"]
	if !ok {
		return "", fmt.Errorf("entity 缺少 fields 字段")
	}

	fieldsSlice, ok := fieldsRaw.([]any)
	if !ok {
		return "", fmt.Errorf("fields 必须为数组")
	}

	fields := make([]api.Field, len(fieldsSlice))
	for i, f := range fieldsSlice {
		fieldMap, ok := f.(map[string]any)
		if !ok {
			return "", fmt.Errorf("field[%d] 必须为对象", i)
		}
		fieldKey, _ := fieldMap["key"].(string)
		fieldName, _ := fieldMap["name"].(string)
		fieldType, _ := fieldMap["type"].(string)
		fields[i] = api.Field{
			Key:         fieldKey,
			Name:        fieldName,
			Type:        fieldType,
			Meta:        getFieldMap(fieldMap, "meta"),
			Properties:  getFieldMap(fieldMap, "properties"),
			Validations: getFieldMap(fieldMap, "validations"),
		}
	}

	constraints, err := extractUniqueConstraints(manifest.Properties)
	if err != nil {
		return "", err
	}

	props := api.EntityProperties{Fields: fields, UniqueConstraints: constraints}
	displayName := defaultName(manifest.Name, manifest.Key)

	_, err = client.GetEntity(manifest.AppKey, manifest.Key)
	if err == nil {
		return "updated", client.UpdateEntity(manifest.Key, displayName, manifest.AppKey, props)
	}
	if !errors.Is(err, api.ErrNotFound) {
		return "", err // 瞬时/传输/非 not-found 业务错误，上抛不创建（避免把 update 降级成 create）
	}

	return "created", client.CreateEntity(manifest.Key, displayName, manifest.AppKey, props)
}

// extractUniqueConstraints 从 YAML properties.uniqueConstraints 解析唯一性约束列表。
// 纯结构性透传（不校验字段存在/类型白名单），合法性由服务端裁决，与 fields 的处理一致。
func extractUniqueConstraints(properties map[string]any) ([]api.UniqueConstraint, error) {
	raw, ok := properties["uniqueConstraints"]
	if !ok || raw == nil {
		return nil, nil
	}
	list, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("uniqueConstraints 必须为数组")
	}

	constraints := make([]api.UniqueConstraint, 0, len(list))
	for i, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("uniqueConstraints[%d] 必须为对象", i)
		}
		name, _ := m["name"].(string)
		fieldsRaw, ok := m["fields"].([]any)
		if !ok {
			return nil, fmt.Errorf("uniqueConstraints[%d].fields 必须为数组", i)
		}
		fields := make([]string, 0, len(fieldsRaw))
		for _, f := range fieldsRaw {
			if fk, ok := f.(string); ok {
				fields = append(fields, fk)
			}
		}
		constraints = append(constraints, api.UniqueConstraint{Name: name, Fields: fields})
	}
	return constraints, nil
}

// applyRelation 从清单应用 Relation：不存在则创建，已存在则更新
func applyRelation(manifest ResourceManifest, client *api.Client) (string, error) {
	if manifest.AppKey == "" {
		return "", fmt.Errorf("relation 缺少 appKey 字段")
	}

	props, err := parseRelationProperties(manifest.Properties)
	if err != nil {
		return "", err
	}

	displayName := defaultName(manifest.Name, manifest.Key)

	_, err = client.GetRelation(manifest.AppKey, manifest.Key)
	if err == nil {
		return "updated", client.UpdateRelation(manifest.Key, displayName, manifest.AppKey, props)
	}
	if !errors.Is(err, api.ErrNotFound) {
		return "", err // 瞬时/传输/非 not-found 业务错误，上抛不创建（避免把 update 降级成 create）
	}

	return "created", client.CreateRelation(manifest.Key, displayName, manifest.AppKey, props)
}

// parseRelationProperties 从 YAML properties map 解析 Relation 的 from/to 端点
// 端点引用通过 entityKey 指向所属 Entity 的 key
func parseRelationProperties(properties map[string]any) (api.RelationProperties, error) {
	fromRaw := getFieldMap(properties, "from")
	if fromRaw == nil {
		return api.RelationProperties{}, fmt.Errorf("relation 缺少 from 字段")
	}
	toRaw := getFieldMap(properties, "to")
	if toRaw == nil {
		return api.RelationProperties{}, fmt.Errorf("relation 缺少 to 字段")
	}

	fromEntityKey, _ := fromRaw["entityKey"].(string)
	fromCardinality, _ := fromRaw["cardinality"].(string)
	toEntityKey, _ := toRaw["entityKey"].(string)
	toCardinality, _ := toRaw["cardinality"].(string)

	return api.RelationProperties{
		From: api.RelationEnd{EntityKey: fromEntityKey, Cardinality: fromCardinality},
		To:   api.RelationEnd{EntityKey: toEntityKey, Cardinality: toCardinality},
	}, nil
}

// getFieldMap 安全获取 map[string]any 类型字段（缺失或类型不符均返回 nil）
func getFieldMap(m map[string]any, key string) map[string]any {
	m2, ok := m[key].(map[string]any)
	if !ok {
		return nil
	}
	return m2
}

// defaultName 返回展示名：name 非空时用 name，否则回退用 key（标识符）。
// 收口「displayName 缺省回退 key」这个在多个 create/apply 路径重复了 8 次的惯用法。
func defaultName(name, key string) string {
	if name == "" {
		return key
	}
	return name
}
