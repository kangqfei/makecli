# #7444 数据模型比对的默认值

当本地清单省略字段配置时，Meta 在读取模型时返回的空对象和默认值会使已同步的表误报变更。现在仅在 Entity diff 中把空配置和空对象等同，按字段类型检查远端多出的键。显式 false、0、null 及未知键仍需逐项匹配。非默认的已存精度或上限仍报告差异。

默认规则来自 Meta 的 FieldConfigService、FieldValidationSupport、DecimalFieldMetadataService 和 make-common 的 FieldValidationConfig、DecimalFieldRules。数字、金额和百分比使用各自的精度与上限。后续调整这些规则时，需同步检查 diff_fields.go 及对应回归用例。

本地比较保留 YAML 数值字面量，ListEntities 保留 JSON 数字精度，两端复用 Agent 的精确数值比较。apply 不启用比较时的处理，不把默认值写回清单。测试覆盖多种字段类型、未知配置、显式值、高精度小数、大整数和退出码。
