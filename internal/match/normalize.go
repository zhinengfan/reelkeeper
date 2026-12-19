// Package match turns a raw title into a TMDB ID and implements the
// correction → alias → TMDB → queue pipeline.
package match

import (
	"regexp"
	"strings"
	"unicode"
)

// Normalization is the painful part of Chinese title matching. Inputs differ in
// width, script (simplified/traditional), punctuation, and season suffixes, so
// every scoring signal compares Normalize(raw) values rather than raw text.
//
// The rules:
//   - full-width → half-width
//   - traditional → simplified (a small common-character map, no dependency)
//   - lowercase
//   - drop punctuation/whitespace/symbols
//   - drop season suffixes: 第N季 / Season N / S01 / S01E01
//   - drop a bracketed or trailing release year
const (
	releaseYear   = `(?:19|20)\d{2}`
	bracketedYear = `[(\[【]\s*` + releaseYear + `\s*[)\]】]`
	trailingYear  = `[\s._·-]+` + releaseYear
	latinSeason   = `(?:\b|_)(?:season\s*\d+|s\d{1,2}(?:e\d{1,4})?)`
	chineseSeason = `第\s*[0-9零一二三四五六七八九十百两兩]+\s*季`
)

var titleSuffix = regexp.MustCompile(`(?:(?:` + bracketedYear + `|` + trailingYear + `|` + latinSeason + `|` + chineseSeason + `)[\s\p{P}\p{S}]*)+$`)

// Normalize returns the comparison key of a title.
func Normalize(raw string) string {
	text := strings.TrimSpace(raw)
	if text == "" {
		return ""
	}

	text = strings.Map(toHalfWidth, text)
	text = strings.ToLower(text)

	text = titleSuffix.ReplaceAllString(text, "")

	text = strings.Map(toSimplified, text)

	var builder strings.Builder
	builder.Grow(len(text))
	for _, r := range text {
		// Keep letters and digits only: this removes every punctuation mark,
		// space, and symbol variant in one pass ("：" "·" "，", emoji …).
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			builder.WriteRune(r)
		}
	}
	return builder.String()
}

// toHalfWidth folds the full-width ASCII block onto its ASCII counterpart.
func toHalfWidth(r rune) rune {
	switch {
	case r == '\u3000': // ideographic space
		return ' '
	case r >= '\uFF01' && r <= '\uFF5E': // ！ … ～
		return r - 0xFEE0
	default:
		return r
	}
}

// traditionalToSimplified is intentionally small: it covers common title
// characters rather than pretending to be a conversion library. Unknown
// traditional characters are left untouched, which is harmless because both
// the query and candidate go through the same function.
var traditionalToSimplified = map[rune]rune{
	'愛': '爱', '與': '与', '們': '们', '這': '这', '個': '个', '訊': '讯',
	'號': '号', '電': '电', '視': '视', '劇': '剧', '國': '国', '語': '语',
	'韓': '韩', '時': '时', '間': '间', '學': '学', '會': '会', '為': '为',
	'爲': '为', '對': '对', '開': '开', '關': '关', '無': '无', '見': '见',
	'現': '现', '發': '发', '髮': '发', '頭': '头', '體': '体', '樂': '乐',
	'園': '园', '樓': '楼', '頂': '顶', '宮': '宫', '廳': '厅', '記': '记',
	'錄': '录', '東': '东', '漢': '汉', '華': '华', '灣': '湾', '臺': '台',
	'颱': '台', '貓': '猫', '龍': '龙', '鳳': '凤', '戰': '战', '爭': '争',
	'場': '场', '業': '业', '產': '产', '區': '区', '縣': '县', '鄉': '乡',
	'鎮': '镇', '軍': '军', '隊': '队', '員': '员', '師': '师', '醫': '医',
	'藥': '药', '護': '护', '兒': '儿', '麼': '么', '於': '于', '後': '后',
	'還': '还', '進': '进', '邊': '边', '裡': '里', '樣': '样', '讓': '让',
	'說': '说', '話': '话', '讀': '读', '寫': '写', '書': '书', '車': '车',
	'馬': '马', '鳥': '鸟', '魚': '鱼', '錢': '钱', '買': '买', '賣': '卖',
	'貴': '贵', '價': '价', '費': '费', '銀': '银', '鐵': '铁', '長': '长',
	'門': '门', '問': '问', '聞': '闻', '陽': '阳', '陰': '阴', '雲': '云',
	'風': '风', '飛': '飞', '點': '点', '熱': '热', '燈': '灯', '燒': '烧',
	'煙': '烟', '紅': '红', '綠': '绿', '藍': '蓝', '黃': '黄', '歲': '岁',
	'億': '亿', '萬': '万', '醜': '丑', '戀': '恋', '誤': '误', '殺': '杀',
	'閉': '闭', '雙': '双', '單': '单', '聲': '声', '響': '响', '夢': '梦',
	'願': '愿', '親': '亲', '寶': '宝', '貝': '贝', '舊': '旧', '歸': '归',
	'來': '来', '帶': '带', '給': '给', '網': '网', '線': '线', '總': '总',
	'統': '统', '動': '动', '鬆': '松', '範': '范', '圍': '围', '條': '条',
	'數': '数', '據': '据', '處': '处', '務': '务', '辦': '办',
	'認': '认', '識': '识', '應': '应', '該': '该', '當': '当', '經': '经',
	'歷': '历', '曆': '历', '檢': '检', '驗': '验', '證': '证',
}

// toSimplified maps one rune through the small table.
func toSimplified(r rune) rune {
	if simplified, ok := traditionalToSimplified[r]; ok {
		return simplified
	}
	return r
}
