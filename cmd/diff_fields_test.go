/**
 * [INPUT]: 依赖 cmd/diff、cmd/diff_fields、cmd/diff_test、internal/api、encoding/json、errors、strings、testing
 * [OUTPUT]: Entity 字段默认值、显式变化和精确数值的回归测试
 * [POS]: 通过模拟 Meta 响应验证真实 YAML 加载及 diff 退出语义
 * [PROTOCOL]: 变更时更新此头部，然后检查 AGENTS.md
 */

package cmd

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/qfeius/makecli/internal/api"
)

func TestFieldDefaultsByType(t *testing.T) {
	type config = map[string]any
	decimal := json.Number("9999999999999.9999999999")
	for _, tc := range []struct {
		kind         string
		props, rules config
	}{
		{"Text", config{}, config{"isRequired": false, "maxLength": 200}},
		{"TextArea", nil, config{"maxLength": 2000}},
		{"Number", config{"precision": 2}, config{"maximum": decimal}},
		{"Currency", config{"decimalPlaces": 2}, config{"isRequired": false, "maximum": decimal}},
		{"Percent", config{"decimalPlaces": 6}, config{"maximum": json.Number("999999999999.999999")}},
		{"File", config{"maxCount": 10}, nil},
		{"MultiUser", config{"maxCount": 1000}, nil},
		{"MultiDepartment", config{"maxCount": 1000}, nil},
		{"Date", config{"format": "yyyy-MM-dd"}, nil},
		{"DateTime", config{"format": "yyyy-MM-dd HH:mm:ss"}, nil},
		{"SingleUser", nil, config{"isRequired": false}},
		{"ID", config{}, config{}},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			kind := "Make.Field." + tc.kind
			remote := api.Field{Type: kind, Properties: tc.props, Validations: tc.rules}
			if got := fieldChanges(localField{Type: kind}, remote); got != "" {
				t.Fatalf("unexpected default drift: %s", got)
			}
		})
	}
}

func TestFieldExplicitDifferences(t *testing.T) {
	type config = map[string]any
	for _, tc := range []struct {
		name, kind    string
		local, remote config
		rule          bool
	}{
		{"false omitted remotely", "Text", config{"isRequired": false}, nil, true},
		{"false to true", "Text", config{"isRequired": false}, config{"isRequired": true}, true},
		{"nondefault required", "SingleSelect", nil, config{"isRequired": true}, true},
		{"explicit zero", "Number", config{"precision": 0}, config{"precision": 2}, false},
		{"remote zero", "Number", nil, config{"precision": 0}, false},
		{"zero minimum", "Number", nil, config{"minimum": 0}, true},
		{"null vs absent", "Text", config{"maxLength": nil}, nil, true},
		{"sibling default with drift", "Text", nil, config{"maxLength": 199, "isRequired": false}, true},
		{"type specific length", "TextArea", nil, config{"maxLength": 200}, true},
		{"nondefault maximum", "Number", nil, config{"maximum": json.Number("9999999999999.9999999998")}, true},
		{"wrong type", "Percent", nil, config{"decimalPlaces": 2}, false},
		{"currency grouping", "Currency", nil, config{"useGrouping": false}, false},
		{"unknown key", "Number", nil, config{"precision": 2, "visible": false}, false},
		{"unknown type", "Custom", nil, config{"isRequired": false}, true},
		{"ID has no validation defaults", "ID", nil, config{"isRequired": false}, true},
		{"string vs number", "Number", nil, config{"precision": "2"}, false},
		{"nested empty", "SingleSelect", config{"x": nil}, config{"x": config{}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kind := "Make.Field." + tc.kind
			local, remote := localField{Type: kind}, api.Field{Type: kind}
			want := "properties changed"
			if tc.rule {
				local.Validations, remote.Validations = tc.local, tc.remote
				want = "validations changed"
			} else {
				local.Properties, remote.Properties = tc.local, tc.remote
			}
			if got := fieldChanges(local, remote); got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		})
	}
}

func TestDiffEntityNumbers(t *testing.T) {
	const source = `key: Ledger
type: Make.Entity
appKey: myapp
properties:
  fields:
    - key: value
      type: Make.Field.Number
      properties: {precision: 0}
      validations: {maximum: 9999999999999.9999999999, isRequired: false}
    - key: extra
      type: Make.Field.Custom
      properties:
        list: [&amount 0.12345678901234567891, *amount, 18446744073709551617, 9007199254740993, "1.00"]
`
	decimal := json.Number("0.12345678901234567891")
	srv := newDiffServer(t, []api.Entity{makeRemoteEntity("Ledger",
		api.Field{Key: "value", Type: "Make.Field.Number", Properties: map[string]any{"precision": 0}, Validations: map[string]any{
			"isRequired": false, "maximum": json.Number("9999999999999.9999999999"),
		}},
		api.Field{Key: "extra", Type: "Make.Field.Custom", Properties: map[string]any{"list": []any{
			decimal, decimal, json.Number("18446744073709551617"), json.Number("9007199254740993"), "1.00",
		}}},
	)}, nil)
	defer srv.Close()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("MAKE_ACCESS_TOKEN", "isolated-fixture-only")
	t.Setenv("MAKE_CLI_CONTEXT", "test")
	stubMetaServer(t, srv.URL)
	for _, tc := range []struct{ from, to, detail string }{
		{"", "", ""},
		{"precision: 0", "precision: 0.0", ""},
		{"0.12345678901234567891", "1.2345678901234567891e-1", ""},
		{"9999999999999.9999999999", "9999999999999.9999999998", "validations changed"},
		{"0.12345678901234567891", "0.12345678901234567892", "properties changed"},
		{"18446744073709551617", "18446744073709551616", "properties changed"},
		{"9007199254740993", "9007199254740992", "properties changed"},
		{`"1.00"`, "1.00", "properties changed"},
	} {
		dir := writeDiffYAML(t, strings.Replace(source, tc.from, tc.to, 1))
		out, err := captureRunDiffStdout(t, dir, outputJSON)
		if tc.detail == "" {
			if err != nil {
				t.Fatalf("equivalent %q: %v %s", tc.to, err, out)
			}
		} else if !errors.Is(err, errDiffFound) || !strings.Contains(out, tc.detail) {
			t.Fatalf("expected drift %q: %v %s", tc.to, err, out)
		}
	}

	// apply 的普通加载路径保持原数值类型，不向清单注入差异比较用的默认值。
	loaded, err := loadResourceManifests(writeDiffYAML(t, source), 2)
	if err != nil {
		t.Fatal(err)
	}
	got := extractLocalFields(loaded[0])
	if _, ok := got[0].Validations["maximum"].(float64); !ok || got[0].Properties["precision"] != 0 || got[1].Validations != nil {
		t.Fatalf("apply manifest changed: %#v", got)
	}
}
