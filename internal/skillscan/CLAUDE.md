# internal/skillscan
rules.go 提供技能文本阻断规则，lexer.go 区分命令与提示文案。与 agent-context-service/internal/skillscan 同步这两个文件和 rules_test.go，按字节核对。只返回规则编号、行号和固定说明。
