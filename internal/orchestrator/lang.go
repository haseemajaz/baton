package orchestrator

import (
	"strings"
	"unicode"
)

// Lang is the language Baton's own fixed texts (refusals, fallbacks, Telegram's cards) are written
// in. The model answers in the language of the message by itself; these texts do not come from it.
type Lang string

// The languages Baton's fixed texts exist in.
const (
	LangEN Lang = "en"
	LangCS Lang = "cs"
)

// czechLetters are letters with a diacritic that only Czech (and a few neighbours) uses among the
// languages the owner writes. The acute vowels are not here: Spanish, French and Portuguese have them.
const czechLetters = "ěščřžýůňťď"

// czechStrong are Czech words (diacritics folded) that are no word of English, Spanish or German,
// so one of them decides: a message typed without diacritics ("pridej projekt") is still Czech.
var czechStrong = setOf("ahoj", "prosim", "dekuji", "diky", "pridej", "pridat", "zkus", "udelej", "udelat",
	"spust", "spustit", "otevri", "ukaz", "nebo", "jsem", "jsou", "jsi", "chci", "musim", "muzes", "muzu",
	"ukol", "ukoly", "polozky", "polozku", "dnes", "zitra", "nezapomen", "postupne", "vsechny", "otevrene",
	"tohle", "tento", "tady", "taky", "protoze", "potom", "neni", "nejsou", "ktery", "ktera", "ktere")

// czechWeak are Czech words that are also words or names elsewhere (jak, kde: KDE; ano; pak; mam;
// proc): two of them together count.
var czechWeak = setOf("jak", "kde", "kdy", "proc", "mam", "ano", "pak", "stav", "projekt", "projekty", "projektu")

// englishWords are common English words that are not Czech words too (no "a", "i", "to", "do", "no",
// "on", "my", "me", "status"): a message with one of them (and no Czech signal) is English; a message
// with none (a name, "ok", "Dej to do projektu garage") has no signal of its own.
var englishWords = setOf("the", "and", "of", "for", "with", "this", "that", "is", "are", "was", "it", "in",
	"you", "we", "an", "please", "add", "fix", "make", "start", "file", "create", "what", "how",
	"why", "when", "where", "can", "could", "should", "will", "does", "not", "yes", "new", "run", "open",
	"show", "tell", "check", "look", "task", "tasks", "project", "projects", "about", "from", "all", "have", "has")

func setOf(ws ...string) map[string]bool {
	m := make(map[string]bool, len(ws))
	for _, w := range ws {
		m[w] = true
	}
	return m
}

// Detect decides from texts whether Baton answers in Czech or English. ok is false when there is
// no signal either way (a project name, "ok"): the caller then keeps the language of the chat so
// far. Czech needs a Czech letter (ěščřžýůňťď), one strong Czech word or two weak ones.
func Detect(texts ...string) (l Lang, ok bool) {
	english := false
	for _, t := range texts {
		t = strings.ToLower(t)
		if strings.ContainsAny(t, czechLetters) {
			return LangCS, true
		}
		weak := 0
		for _, w := range strings.FieldsFunc(fold(t), func(r rune) bool { return !unicode.IsLetter(r) }) {
			switch {
			case czechStrong[w]:
				return LangCS, true
			case czechWeak[w]:
				weak++
			case englishWords[w]:
				english = true
			}
		}
		if weak >= 2 {
			return LangCS, true
		}
	}
	return LangEN, english
}

// DetectLang is Detect without the signal: Czech when there is a Czech signal, English otherwise.
func DetectLang(texts ...string) Lang {
	l, _ := Detect(texts...)
	return l
}

// Tr picks the text of the language; English is the default.
func (l Lang) Tr(en, cs string) string {
	if l == LangCS && cs != "" {
		return cs
	}
	return en
}

// fold is s lowercased with the Czech diacritics removed: how names and messages are compared.
func fold(s string) string { return czechFold.Replace(strings.ToLower(s)) }
