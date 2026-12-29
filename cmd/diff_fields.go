/**
 * [INPUT]: 依赖 fmt、encoding/json、maps、gopkg.in/yaml.v3、cmd/apply、cmd/agent_manifest_input 和 cmd/diff 的数值比较
 * [OUTPUT]: fieldDefaults、fieldPropertiesForDiff、fieldSettingsEqual、prepareEntityDiff
 * [POS]: Entity diff 专用，识别 Meta 回填的字段配置，保留本地精确数字
 * [PROTOCOL]: 变更时更新此头部，然后检查 AGENTS.md
 */

package cmd

import (
	"encoding/json"
	"fmt"
	"maps"

	"gopkg.in/yaml.v3"
)

// fieldDefaults 仅列出 Meta FieldConfigService 按类型回填的值。
// Number/Currency 使用 DecimalFieldRules，Percent 使用 FieldValidationSupport。
// 更新时沿用的历史非默认精度、上限等不能视为新建默认值。
func fieldDefaults(kind string) (properties, validations map[string]any) {
	const decimalMaximum = json.Number("9999999999999.9999999999")
	validations = map[string]any{"isRequired": false}
	switch kind {
	case "Make.Field.Text":
		validations["maxLength"] = 200
	case "Make.Field.TextArea":
		validations["maxLength"] = 2000
	case "Make.Field.Number":
		properties = map[string]any{"precision": 2}
		validations["maximum"] = decimalMaximum
	case "Make.Field.Currency":
		properties = map[string]any{"decimalPlaces": 2}
		validations["maximum"] = decimalMaximum
	case "Make.Field.Percent":
		properties = map[string]any{"decimalPlaces": 6}
		validations["maximum"] = json.Number("999999999999.999999")
	case "Make.Field.File":
		properties = map[string]any{"maxCount": 10}
	case "Make.Field.MultiUser", "Make.Field.MultiDepartment":
		properties = map[string]any{"maxCount": 1000}
	case "Make.Field.Date":
		properties = map[string]any{"format": "yyyy-MM-dd"}
	case "Make.Field.DateTime":
		properties = map[string]any{"format": "yyyy-MM-dd HH:mm:ss"}
	case "Make.Field.SingleSelect", "Make.Field.MultiSelect", "Make.Field.DateRange",
		"Make.Field.SingleUser", "Make.Field.SingleDepartment", "Make.Field.URL", "Make.Field.Lookup":
		// 仅使用 FieldValidationConfig 的默认必填标记。
	default:
		return nil, nil
	}
	return properties, validations
}

// fieldPropertiesForDiff 只剔除本地未声明的只读派生值和运行计数。
// 保留完整的关系、目标键和编码规则，不能把显式 null 当作省略。
func fieldPropertiesForDiff(kind string, local, remote map[string]any) map[string]any {
	switch kind {
	case "Make.Field.Lookup":
		// Meta 按关系对端字段推导类型，保存配置时清空。
		if _, declared := local["targetFieldType"]; !declared {
			remote = maps.Clone(remote)
			delete(remote, "targetFieldType")
		}
	case "Make.Field.ID":
		// 发号器从 0 开始递增。只有本地声明了 rule 且省略 code 时才忽略计数。
		rule, stored := getFieldMap(local, "rule"), getFieldMap(remote, "rule")
		if _, declared := rule["code"]; rule != nil && !declared && stored != nil {
			remote = maps.Clone(remote)
			stored = maps.Clone(stored)
			delete(stored, "code")
			remote["rule"] = stored
		}
	}
	return remote
}

// fieldSettingsEqual 将 nil 和空对象视为无配置。仅允许远端补齐本地省略的默认键。
// 显式配置（含 false、0、null）必须在远端存在且值相等，嵌套配置完整比较。
func fieldSettingsEqual(local, remote, defaults map[string]any) bool {
	for key, want := range local {
		if got, ok := remote[key]; !ok || !jsonDeepEqual(want, got) {
			return false
		}
	}
	for key, got := range remote {
		if _, ok := local[key]; ok {
			continue
		}
		if def, ok := defaults[key]; !ok || !jsonDeepEqual(def, got) {
			return false
		}
	}
	return true
}

// prepareEntityDiff 在同一份 YAML 文档中恢复字段数值字面量，避免通用解码先将小数
// 舍入为 float64。只在 diff 加载时启用，apply 仍使用原有的清单和序列化路径。
func prepareEntityDiff(doc *yaml.Node, manifest *ResourceManifest) error {
	if manifest.Type != "Make.Entity" {
		return nil
	}
	var src struct {
		Properties struct {
			Fields []struct {
				Properties  yaml.Node
				Validations yaml.Node
			}
		}
	}
	if err := doc.Decode(&src); err != nil {
		return err
	}
	fields, _ := manifest.Properties["fields"].([]any)
	if len(fields) != len(src.Properties.Fields) {
		return fmt.Errorf("properties.fields 解析结果不一致")
	}
	for i := range src.Properties.Fields {
		source := &src.Properties.Fields[i]
		field, _ := fields[i].(map[string]any)
		if err := restoreFieldNumbers(&source.Properties, getFieldMap(field, "properties")); err != nil {
			return err
		}
		if err := restoreFieldNumbers(&source.Validations, getFieldMap(field, "validations")); err != nil {
			return err
		}
	}
	return nil
}

func restoreFieldNumbers(node *yaml.Node, values map[string]any) error {
	if len(values) == 0 {
		return nil
	}
	var items map[string]yaml.Node
	if err := node.Decode(&items); err != nil {
		return err
	}
	for key, child := range items {
		value, err := exactFieldValue(&child, values[key])
		if err != nil {
			return err
		}
		values[key] = value
	}
	return nil
}

func exactFieldValue(node *yaml.Node, value any) (any, error) {
	if node.Kind == yaml.AliasNode {
		node = node.Alias
	}
	switch v := value.(type) {
	case map[string]any:
		return v, restoreFieldNumbers(node, v)
	case []any:
		var children []yaml.Node
		if err := node.Decode(&children); err != nil {
			return nil, err
		}
		if len(v) != len(children) {
			return nil, fmt.Errorf("字段数组解析结果不一致")
		}
		for i := range children {
			item, err := exactFieldValue(&children[i], v[i])
			if err != nil {
				return nil, err
			}
			v[i] = item
		}
	case float64:
		return parseYAMLJSONNumber(node.Value, node.ShortTag())
	case string:
		if node.Style == 0 && node.ShortTag() == "!!str" && isYAMLFloatOverflowLiteral(node.Value) {
			return parseYAMLJSONNumber(node.Value, "!!float")
		}
	}
	return value, nil
}
