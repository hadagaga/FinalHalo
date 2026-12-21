package prompt

import (
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
)

// LoadOverridesFile 从 TOML 文件加载本次运行的提示词覆盖。
// 仅允许内置角色键（default / subagent / archive / notice），出现未知键时返回错误。
func LoadOverridesFile(path string) (Overrides, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取提示词文件失败: %w", err)
	}
	var raw map[string]any
	if err := toml.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("解析提示词 TOML 失败: %w", err)
	}
	out := make(Overrides, len(raw))
	var unknown []string
	for k, v := range raw {
		if Builtin(k) == "" {
			unknown = append(unknown, k)
			continue
		}
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("提示词键 %q 的值必须为字符串", k)
		}
		if text := strings.TrimSpace(s); text != "" {
			out[k] = text
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return nil, fmt.Errorf("存在未知提示词键 %v（仅支持 default, subagent, archive, notice）", unknown)
	}
	return out, nil
}
