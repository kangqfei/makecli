// [INPUT]: 公开和控制台 OpenAPI 共用的 PluginBindingStatus 与依赖定义。
// [OUTPUT]: BindingStatus.UnmarshalJSON 在投影前校验字段、枚举和日期，不回显服务端内容。
// [POS]: Agent 与飞书接口共用的绑定状态响应边界。
// [PROTOCOL]: 变更时更新此头部，然后检查 AGENTS.md
package api

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

//go:embed binding_status.schema.json
var bindingStatusSchema []byte

var loadBindingStatusSchema = sync.OnceValues(func() (*jsonschema.Schema, error) {
	const uri = "mem:///binding_status.schema.json"
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(bindingStatusSchema))
	if err != nil {
		return nil, err
	}
	compiler := jsonschema.NewCompiler()
	compiler.AssertFormat()
	if err := compiler.AddResource(uri, doc); err != nil {
		return nil, err
	}
	return compiler.Compile(uri)
})

func (status *BindingStatus) UnmarshalJSON(data []byte) error {
	schema, err := loadBindingStatusSchema()
	if err != nil {
		return errors.New("无法加载绑定状态契约")
	}
	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(data))
	if err != nil || schema.Validate(value) != nil {
		return errors.New("bindingStatus 不符合接口契约")
	}
	type wire BindingStatus
	var decoded wire
	if err := json.Unmarshal(data, &decoded); err != nil {
		return errors.New("无法解析 bindingStatus")
	}
	*status = BindingStatus(decoded)
	return nil
}
