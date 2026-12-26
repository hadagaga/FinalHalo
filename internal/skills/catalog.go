// Package skills 提供本地 Agent Skills 的离线目录加载、双语 BM25 检索与 Chat 路由提示词组装。
// 零第三方依赖；优先读取 catalog.json，其次 registry.yaml，最后直接扫描 SKILL.md。
package skills

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultDescRunes 控制写入目录与路由前缀的单条描述长度。
	DefaultDescRunes = 180
)

// Skill 单个技能的精简元数据。
type Skill struct {
	Name        string   `json:"name"`
	Categories  []string `json:"categories,omitempty"`
	Description string   `json:"description"`
	Path        string   `json:"path,omitempty"`
	Headings    []string `json:"headings,omitempty"`
}

// Catalog 可持久化的技能目录快照（无向量、无 API Key）。
type Catalog struct {
	fromJSON  bool    // 静态索引不依赖 SKILL.md，刷新时无需遍历技能目录。
	Skills    []Skill `json:"skills"`
	Count     int     `json:"count"`
	CreatedAt string  `json:"created_at"`
	SourceDir string  `json:"-"` // 运行期技能根目录（用于 op=get 直读 SKILL.md）
}

// Hit 统一检索结果。
type Hit struct {
	Name        string   `json:"name"`
	Score       float64  `json:"score,omitempty"`
	Reason      string   `json:"reason,omitempty"`
	Source      string   `json:"source"`
	Categories  []string `json:"categories,omitempty"`
	Description string   `json:"description"`
	Path        string   `json:"path,omitempty"`
}

type cacheEntry struct {
	cat     *Catalog
	sig     string
	checked time.Time
}

var (
	cacheMu sync.Mutex
	cache   = map[string]cacheEntry{}
)

// ClearCache 清空进程内目录缓存（供测试或索引重建后调用）。
func ClearCache() {
	cacheMu.Lock()
	clear(cache)
	cacheMu.Unlock()
}

// LoadCached 按 skillsDir 缓存加载技能目录（每 5 秒检查一次源签名，避免热路径重复扫盘）。
// 若目录不存在或为空返回 nil, nil。
func LoadCached(skillsDir string) (*Catalog, error) {
	skillsDir = strings.TrimSpace(skillsDir)
	if skillsDir == "" {
		return nil, nil
	}
	absDir, err := filepath.Abs(skillsDir)
	if err != nil {
		absDir = skillsDir
	}
	catOverride := strings.TrimSpace(os.Getenv("SKILL_SEARCH_CATALOG"))
	if catOverride == "" {
		catOverride = strings.TrimSpace(os.Getenv("FINALHALO_SKILLS_CATALOG"))
	}
	key := absDir + "\x00" + catOverride

	cacheMu.Lock()
	ent, ok := cache[key]
	if ok && time.Since(ent.checked) < 5*time.Second {
		cacheMu.Unlock()
		return ent.cat, nil
	}
	cacheMu.Unlock()

	static := !ok || ent.cat != nil && ent.cat.fromJSON
	sig := sourceSignature(absDir, catOverride, static)
	cacheMu.Lock()
	if ent, ok := cache[key]; ok && ent.sig == sig && sig != "" {
		ent.checked = time.Now()
		cache[key] = ent
		cacheMu.Unlock()
		return ent.cat, nil
	}
	cacheMu.Unlock()

	cat, err := Load(absDir, catOverride)
	if err != nil {
		return nil, err
	}
	if (cat != nil && cat.fromJSON) != static {
		sig = sourceSignature(absDir, catOverride, !static)
	}
	cacheMu.Lock()
	cache[key] = cacheEntry{cat: cat, sig: sig, checked: time.Now()}
	cacheMu.Unlock()
	return cat, nil
}

func sourceSignature(skillsDir, catOverride string, static bool) string {
	var parts []string
	addStat := func(p string) {
		if p == "" {
			return
		}
		if fi, err := os.Stat(p); err == nil {
			parts = append(parts, fmt.Sprintf("%s:%d:%d", p, fi.Size(), fi.ModTime().UnixNano()))
		}
	}
	addStat(catOverride)
	parent := filepath.Dir(skillsDir)
	addStat(filepath.Join(parent, "catalog.json"))
	addStat(filepath.Join(parent, "registry.yaml"))
	addStat(skillsDir)
	if !static {
		_ = walkSkillFiles(skillsDir, addStat)
	}
	return strings.Join(parts, "|")
}

// Load 按优先级加载技能目录：
//  1. 显式 catalogPath（如 SKILL_SEARCH_CATALOG / FINALHALO_SKILLS_CATALOG）
//  2. <parent(skillsDir)>/catalog.json
//  3. <parent(skillsDir)>/registry.yaml（自动补齐 skillsDir/*/SKILL.md 的 ##/### 标题）
//  4. 扫描 skillsDir/*/SKILL.md
func Load(skillsDir, catalogPath string) (*Catalog, error) {
	if catalogPath != "" {
		if cat, err := ReadCatalog(catalogPath); err == nil && len(cat.Skills) > 0 {
			cat.SourceDir = skillsDir
			return cat, nil
		}
	}
	parent := filepath.Dir(skillsDir)
	if filepath.Base(skillsDir) == "skills" {
		if cat, err := ReadCatalog(filepath.Join(parent, "catalog.json")); err == nil && len(cat.Skills) > 0 {
			cat.SourceDir = skillsDir
			return cat, nil
		}
		regPath := filepath.Join(parent, "registry.yaml")
		if info, err := os.Stat(regPath); err == nil && !info.IsDir() {
			list, perr := ParseRegistryYAML(regPath)
			if perr != nil {
				return nil, perr
			}
			if len(list) > 0 {
				EnrichHeadings(list, skillsDir)
				truncateDescs(list, DefaultDescRunes)
				return &Catalog{Skills: list, Count: len(list), SourceDir: skillsDir}, nil
			}
		}
	}
	if info, err := os.Stat(skillsDir); err != nil || !info.IsDir() {
		return nil, nil
	}
	list, err := ScanSkillsDir(skillsDir, true)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, nil
	}
	truncateDescs(list, DefaultDescRunes)
	return &Catalog{Skills: list, Count: len(list), SourceDir: skillsDir}, nil
}

// ReadCatalog 读取 catalog.json。
func ReadCatalog(path string) (*Catalog, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cat Catalog
	if err := json.Unmarshal(data, &cat); err != nil {
		return nil, fmt.Errorf("decode catalog: %w", err)
	}
	cat.Count = len(cat.Skills)
	cat.fromJSON = true
	return &cat, nil
}

// WriteCatalog 原子写入 catalog.json。
func WriteCatalog(path string, cat *Catalog) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	sort.Slice(cat.Skills, func(i, j int) bool { return cat.Skills[i].Name < cat.Skills[j].Name })
	cat.Count = len(cat.Skills)
	data, err := json.Marshal(cat)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// BuildCatalog 从 registry.yaml 或 skillsDir 生成目录快照。
func BuildCatalog(registryPath, skillsDir string, includeHeadings bool, maxDesc int) (*Catalog, error) {
	if registryPath == "" && skillsDir == "" {
		return nil, errors.New("must specify registry or skills-dir")
	}
	var (
		list []Skill
		err  error
	)
	if registryPath != "" {
		list, err = ParseRegistryYAML(registryPath)
		if err != nil {
			return nil, err
		}
		if includeHeadings && skillsDir != "" {
			EnrichHeadings(list, skillsDir)
		}
	} else {
		list, err = ScanSkillsDir(skillsDir, includeHeadings)
		if err != nil {
			return nil, err
		}
	}
	if len(list) == 0 {
		return nil, errors.New("no skills found")
	}
	truncateDescs(list, maxDesc)
	return &Catalog{
		Skills:    list,
		Count:     len(list),
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
		SourceDir: skillsDir,
	}, nil
}

func truncateDescs(list []Skill, maxRunes int) {
	for i := range list {
		list[i].Description = collapseWhitespace(list[i].Description)
		if maxRunes > 0 {
			if r := []rune(list[i].Description); len(r) > maxRunes {
				list[i].Description = strings.TrimSpace(string(r[:maxRunes])) + "..."
			}
		}
	}
}

// CategorySummary 返回排序后的 "category (count)" 文本，供启动快照注入。
func (c *Catalog) CategorySummary() string {
	if c == nil || len(c.Skills) == 0 {
		return ""
	}
	counts := map[string]int{}
	for _, s := range c.Skills {
		for _, cat := range s.Categories {
			counts[cat]++
		}
	}
	if len(counts) == 0 {
		return fmt.Sprintf("all (%d)", len(c.Skills))
	}
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for i, k := range keys {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "%s (%d)", k, counts[k])
	}
	return b.String()
}

// FilterByCategory 按真实 categories 数组筛选（空串返回全部）。
func (c *Catalog) FilterByCategory(category string) []Skill {
	if c == nil {
		return nil
	}
	want := strings.TrimSpace(category)
	if want == "" {
		out := make([]Skill, len(c.Skills))
		copy(out, c.Skills)
		return out
	}
	var out []Skill
	for _, s := range c.Skills {
		for _, cat := range s.Categories {
			if cat == want {
				out = append(out, s)
				break
			}
		}
	}
	return out
}

// SkillFilePath 解析技能对应的 SKILL.md 路径（优先绝对路径，供 read_file / bash 直接读取）。
func (c *Catalog) SkillFilePath(s Skill) string {
	if s.Path != "" && filepath.IsAbs(s.Path) {
		if strings.HasSuffix(s.Path, "SKILL.md") {
			return s.Path
		}
		return filepath.Join(s.Path, "SKILL.md")
	}
	if c != nil && c.SourceDir != "" {
		rel := filepath.Join(s.Name, "SKILL.md")
		if s.Path != "" {
			if strings.HasSuffix(s.Path, "SKILL.md") {
				rel = s.Path
			} else if strings.HasPrefix(s.Path, "skills/") {
				rel = filepath.Join(strings.TrimPrefix(s.Path, "skills/"), "SKILL.md")
			} else {
				rel = filepath.Join(s.Path, "SKILL.md")
			}
		}
		return filepath.Join(c.SourceDir, rel)
	}
	return s.Path
}

// ParseRegistryYAML 无第三方依赖解析 skills-manager registry.yaml 子集。
func ParseRegistryYAML(path string) ([]Skill, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
	var skills []Skill
	var cur *Skill
	inSkills := false
	inCats := false
	inDescBlock := false
	descFold := false
	var descLines []string
	var descIndent int

	flushDesc := func() {
		if cur == nil || !inDescBlock {
			return
		}
		if descFold {
			cur.Description = collapseWhitespace(strings.Join(descLines, " "))
		} else {
			cur.Description = strings.TrimSpace(strings.Join(descLines, "\n"))
		}
		inDescBlock = false
		descLines = nil
		descIndent = 0
	}
	flushCur := func() {
		flushDesc()
		if cur != nil {
			cur.Description = strings.TrimSpace(cur.Description)
			skills = append(skills, *cur)
			cur = nil
		}
		inCats = false
	}

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if inDescBlock {
			if trimmed == "" {
				descLines = append(descLines, "")
				continue
			}
			ind := leadingSpaces(line)
			if descIndent == 0 {
				if ind >= 6 {
					descIndent = ind
				} else {
					flushDesc()
				}
			}
			if inDescBlock && ind >= descIndent {
				descLines = append(descLines, strings.TrimSpace(line[descIndent:]))
				continue
			}
			flushDesc()
		}
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		ind := leadingSpaces(line)
		if ind == 0 {
			if trimmed == "skills:" {
				inSkills = true
				continue
			}
			if inSkills {
				flushCur()
				inSkills = false
			}
			continue
		}
		if !inSkills {
			continue
		}
		if ind == 2 && strings.HasSuffix(trimmed, ":") {
			flushCur()
			name := unquoteYAML(strings.TrimSpace(strings.TrimSuffix(trimmed, ":")))
			cur = &Skill{Name: name}
			continue
		}
		if cur == nil {
			continue
		}
		if inCats {
			if ind >= 4 && strings.HasPrefix(trimmed, "- ") {
				if item := unquoteYAML(strings.TrimSpace(strings.TrimPrefix(trimmed, "- "))); item != "" {
					cur.Categories = append(cur.Categories, item)
				}
				continue
			}
			inCats = false
		}
		if ind != 4 {
			continue
		}
		switch {
		case strings.HasPrefix(trimmed, "path:"):
			cur.Path = unquoteYAML(strings.TrimSpace(strings.TrimPrefix(trimmed, "path:")))
		case strings.HasPrefix(trimmed, "categories:"):
			rest := strings.TrimSpace(strings.TrimPrefix(trimmed, "categories:"))
			if rest == "" {
				inCats = true
			} else if strings.HasPrefix(rest, "[") && strings.HasSuffix(rest, "]") {
				inner := strings.TrimSpace(rest[1 : len(rest)-1])
				if inner != "" {
					for _, part := range strings.Split(inner, ",") {
						if v := unquoteYAML(strings.TrimSpace(part)); v != "" {
							cur.Categories = append(cur.Categories, v)
						}
					}
				}
			}
		case strings.HasPrefix(trimmed, "description:"):
			rest := strings.TrimSpace(strings.TrimPrefix(trimmed, "description:"))
			switch rest {
			case ">", ">-", ">+", "|", "|-", "|+":
				inDescBlock = true
				descFold = strings.HasPrefix(rest, ">")
				descLines = nil
				descIndent = 0
			default:
				cur.Description = unquoteYAML(rest)
			}
		}
	}
	flushCur()
	sort.Slice(skills, func(i, j int) bool { return skills[i].Name < skills[j].Name })
	return skills, nil
}

func walkSkillFiles(root string, visit func(string)) error {
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.IsDir() {
			if strings.HasPrefix(d.Name(), ".") && path != root {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() != "SKILL.md" {
			return nil
		}
		visit(path)
		return nil
	})
}

// ScanSkillsDir 遍历目录下所有 SKILL.md 并解析 frontmatter。
func ScanSkillsDir(root string, includeHeadings bool) ([]Skill, error) {
	var skills []Skill
	err := walkSkillFiles(root, func(path string) {
		s, err := parseSkillMD(path, includeHeadings)
		if err == nil && s.Name != "" {
			skills = append(skills, s)
		}
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(skills, func(i, j int) bool { return skills[i].Name < skills[j].Name })
	return skills, nil
}

func parseSkillMD(path string, includeHeadings bool) (Skill, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Skill{}, err
	}
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	s := Skill{Name: filepath.Base(filepath.Dir(path)), Path: path}
	body := text
	if strings.HasPrefix(text, "---\n") {
		if end := strings.Index(text[4:], "\n---"); end >= 0 {
			parseFrontmatter(text[4:4+end], &s)
			body = text[4+end+4:]
		}
	}
	if includeHeadings {
		s.Headings = extractHeadings(body, 12)
	}
	return s, nil
}

func parseFrontmatter(fm string, s *Skill) {
	lines := strings.Split(fm, "\n")
	inDesc := false
	descFold := false
	var descLines []string
	flushDesc := func() {
		if !inDesc {
			return
		}
		if descFold {
			s.Description = collapseWhitespace(strings.Join(descLines, " "))
		} else {
			s.Description = strings.TrimSpace(strings.Join(descLines, "\n"))
		}
		inDesc = false
		descLines = nil
	}
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if inDesc {
			if trimmed == "" {
				descLines = append(descLines, "")
				continue
			}
			if leadingSpaces(line) >= 2 {
				descLines = append(descLines, trimmed)
				continue
			}
			flushDesc()
		}
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		switch {
		case strings.HasPrefix(trimmed, "name:"):
			if v := unquoteYAML(strings.TrimSpace(strings.TrimPrefix(trimmed, "name:"))); v != "" {
				s.Name = v
			}
		case strings.HasPrefix(trimmed, "description:"):
			rest := strings.TrimSpace(strings.TrimPrefix(trimmed, "description:"))
			switch rest {
			case ">", ">-", ">+", "|", "|-", "|+":
				inDesc = true
				descFold = strings.HasPrefix(rest, ">")
				descLines = nil
			default:
				s.Description = unquoteYAML(rest)
			}
		}
	}
	flushDesc()
}

func extractHeadings(body string, limit int) []string {
	var out []string
	inCode := false
	sc := bufio.NewScanner(strings.NewReader(body))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "```") {
			inCode = !inCode
			continue
		}
		if inCode {
			continue
		}
		if strings.HasPrefix(line, "## ") || strings.HasPrefix(line, "### ") {
			h := strings.TrimSpace(strings.TrimLeft(line, "#"))
			if h != "" {
				out = append(out, h)
				if len(out) >= limit {
					break
				}
			}
		}
	}
	return out
}

// EnrichHeadings 从 skillsDir/<name>/SKILL.md 提取 ##/### 标题并入目录。
func EnrichHeadings(skills []Skill, baseDir string) {
	if baseDir == "" {
		return
	}
	for i := range skills {
		candidate := filepath.Join(baseDir, skills[i].Name, "SKILL.md")
		if raw, err := os.ReadFile(candidate); err == nil {
			text := strings.ReplaceAll(string(raw), "\r\n", "\n")
			body := text
			if strings.HasPrefix(text, "---\n") {
				if end := strings.Index(text[4:], "\n---"); end >= 0 {
					body = text[4+end+4:]
				}
			}
			skills[i].Headings = extractHeadings(body, 12)
		}
	}
}

func leadingSpaces(s string) int {
	n := 0
	for n < len(s) && s[n] == ' ' {
		n++
	}
	return n
}

func unquoteYAML(s string) string {
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		if u, err := strconv.Unquote(s); err == nil {
			return u
		}
		return s[1 : len(s)-1]
	}
	if len(s) >= 2 && s[0] == '\'' && s[len(s)-1] == '\'' {
		return strings.ReplaceAll(s[1:len(s)-1], "''", "'")
	}
	return s
}

func collapseWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
