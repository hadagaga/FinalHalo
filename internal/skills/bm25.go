package skills

import (
	"math"
	"sort"
	"strings"
	"unicode"
)

var bm25Stopwords = map[string]bool{
	"the": true, "and": true, "for": true, "with": true, "when": true, "use": true,
	"this": true, "that": true, "from": true, "into": true, "are": true, "you": true,
	"your": true, "flag": true, "ctf": true, "how": true, "what": true, "can": true,
	"in": true, "on": true, "to": true, "of": true, "or": true, "a": true, "an": true, "is": true,
}

func tokenizeBM25(s string) []string {
	low := strings.ToLower(s)
	var out []string
	var ascii strings.Builder
	var cjk []rune

	flushASCII := func() {
		if ascii.Len() == 0 {
			return
		}
		tok := ascii.String()
		ascii.Reset()
		if len(tok) >= 2 && !bm25Stopwords[tok] {
			out = append(out, tok)
		}
	}
	flushCJK := func() {
		if len(cjk) == 0 {
			return
		}
		if len(cjk) == 1 {
			out = append(out, string(cjk))
		} else {
			for i := 0; i+1 < len(cjk); i++ {
				out = append(out, string(cjk[i:i+2]))
			}
		}
		cjk = cjk[:0]
	}

	for _, r := range low {
		if unicode.Is(unicode.Han, r) {
			flushASCII()
			cjk = append(cjk, r)
		} else if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
			flushCJK()
			ascii.WriteRune(r)
		} else {
			flushASCII()
			flushCJK()
		}
	}
	flushASCII()
	flushCJK()
	return out
}

func uniqueQueryTokens(query string) []string {
	base := tokenizeBM25(query)
	seen := make(map[string]bool, len(base))
	out := make([]string, 0, len(base))
	for _, t := range base {
		if t != "" && !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	return out
}

// SearchBM25 使用离线加权字段 BM25（CJK bigram）检索技能。
func SearchBM25(list []Skill, query string, top int) []Hit {
	n := len(list)
	if n == 0 || top <= 0 {
		return nil
	}
	qTokens := uniqueQueryTokens(query)
	if len(qTokens) == 0 {
		return nil
	}

	type docTF struct {
		tf  map[string]float64
		len float64
	}
	docs := make([]docTF, n)
	df := make(map[string]int)
	var sumLen float64
	for i, s := range list {
		tf := make(map[string]float64)
		addField := func(text string, w float64) {
			for _, tok := range tokenizeBM25(text) {
				tf[tok] += w
			}
		}
		addField(s.Name, 3.0)
		addField(strings.Join(s.Categories, " "), 2.0)
		addField(strings.Join(s.Headings, " "), 1.5)
		addField(s.Description, 1.0)
		var dlen float64
		for tok, c := range tf {
			df[tok]++
			dlen += c
		}
		docs[i] = docTF{tf: tf, len: dlen}
		sumLen += dlen
	}
	avgLen := sumLen / float64(n)
	if avgLen == 0 {
		avgLen = 1
	}

	const k1, b = 1.2, 0.75
	type scored struct {
		i     int
		score float64
	}
	var ranked []scored
	for i, d := range docs {
		var score float64
		for _, qt := range qTokens {
			cnt := d.tf[qt]
			if cnt == 0 {
				continue
			}
			docFreq := float64(df[qt])
			idf := math.Log((float64(n)-docFreq+0.5)/(docFreq+0.5) + 1.0)
			tfNorm := (cnt * (k1 + 1.0)) / (cnt + k1*(1.0-b+b*(d.len/avgLen)))
			score += idf * tfNorm
		}
		if score > 0 {
			ranked = append(ranked, scored{i: i, score: score})
		}
	}
	sort.Slice(ranked, func(a, b int) bool {
		if ranked[a].score != ranked[b].score {
			return ranked[a].score > ranked[b].score
		}
		return list[ranked[a].i].Name < list[ranked[b].i].Name
	})
	if len(ranked) > top {
		ranked = ranked[:top]
	}
	hits := make([]Hit, len(ranked))
	for idx, sc := range ranked {
		sk := list[sc.i]
		hits[idx] = Hit{
			Name:        sk.Name,
			Score:       math.Round(sc.score*1000) / 1000,
			Source:      "bm25",
			Categories:  sk.Categories,
			Description: sk.Description,
			Path:        sk.Path,
		}
	}
	return hits
}
