package schedule

import (
	"regexp"
	"strings"
	"time"
)

// Verbs of a chat command.
const (
	VerbRun    = "run"
	VerbRemind = "remind"
)

// Command is a chat message Baton handles itself, without a model: "run T-5 at 02:00" or
// "remind me Friday to renew the certificate".
type Command struct {
	Verb string
	Item string // "T-5", or ""
	When string // as written; "" = a reminder without a time
	Text string // what to remind about; "" = none given
}

var (
	runRe    = regexp.MustCompile(`(?i)^(?:run|start|spusť|spust)\s+([tT]-\d+)\s+(.+)$`)
	remindRe = regexp.MustCompile(`(?is)^(?:remind\s+me|připomeň\s+mi|pripomen\s+mi)[\s,:]+(.+)$`)
	itemRe   = regexp.MustCompile(`(?i)\bT-\d+\b`)
	// "remind me what/how ..." asks for an answer, not for a message later.
	questionRe = regexp.MustCompile(`(?i)^[\s,:]*(?:what|how|why|who|where|which|when|whether|co|jak|proč|proc|kdo|kde|který|ktery|kdy)(?:[\s,?]|$)`)
)

// ParseCommand recognizes the two commands. A "run" whose time is not understood is not a command
// (the message goes to the model as usual).
func ParseCommand(text string, now time.Time, loc *time.Location) (Command, bool) {
	text = strings.TrimRight(strings.TrimSpace(text), ".!")
	if m := runRe.FindStringSubmatch(text); m != nil {
		if _, err := ParseWhen(m[2], now, loc); err != nil {
			return Command{}, false
		}
		return Command{Verb: VerbRun, Item: strings.ToUpper(m[1]), When: m[2]}, true
	}
	m := remindRe.FindStringSubmatch(text)
	if m == nil || questionRe.MatchString(m[1]) {
		return Command{}, false
	}
	c := Command{Verb: VerbRemind, Item: strings.ToUpper(itemRe.FindString(m[1]))}
	w := strings.Fields(m[1])
	rest := w
	parses := func(part []string) bool {
		_, err := ParseWhen(strings.Join(part, " "), now, loc)
		return err == nil
	}
	// The longest time at the start of the message, else the longest at its end. Whenever another
	// time may be meant, When stays empty and the owner is asked: a guessed time is a lost reminder.
	for n := len(w); n > 0; n-- {
		if parses(w[:n]) {
			if !startsTimely(w[n:]) && !endsTimely(w[n:], parses) && !atNumber(w[n:]) {
				c.When, rest = strings.Join(w[:n], " "), w[n:]
			}
			c.Text = strip(rest)
			return c, true
		}
	}
	if !startsTimely(w) {
		for n := range w {
			if parses(w[n:]) {
				if n == 0 || !marker(w[n-1]) && !timely(w[n-1]) && !refines(w[n-1]) && !atNumber(w[:n]) && !bareHour(w[n:]) {
					c.When, rest = strings.Join(w[n:], " "), w[:n]
				}
				break
			}
		}
	}
	c.Text = strip(rest)
	return c, true
}

func strip(rest []string) string {
	if len(rest) > 1 {
		switch bare(rest[0]) {
		case "to", "that", "že", "ze", "ať", "at":
			rest = rest[1:]
		}
	}
	return strings.Join(rest, " ")
}

var (
	// dayPartRe matches words that say when, beside the weekdays.
	dayPartRe = regexp.MustCompile(`^(?:today|tonight|tomorrow|yesterday|morning|afternoon|evening|night|noon|midnight|week|weekend|month|am|pm|a\.m|p\.m|dnes|zítra|zitra|pozítří|pozitri|ráno|rano|dopoledne|poledne|odpoledne|večer|vecer|noc|týden|tyden|víkend|vikend|měsíc|mesic)$`)
	numberRe  = regexp.MustCompile(`^\d{1,2}(?:[:.]\d{2})?(?:am|pm|a\.m\.?|p\.m\.?|h)?$|^\d{1,2}(?:st|nd|rd|th)$|^\d{4}-\d{2}-\d{2}$|^\d{1,2}\.\d{1,2}\.`)
)

func bare(word string) string { return strings.ToLower(strings.Trim(word, ",:;()-")) }

// timely reports a word that says when.
func timely(word string) bool {
	word = bare(word)
	_, day := weekdays[word]
	return day || dayPartRe.MatchString(word) || numberRe.MatchString(word)
}

// startsTimely reports that what follows a time still talks about when ("tomorrow | evening").
func startsTimely(w []string) bool {
	for i, x := range w {
		if i == 0 && refines(x) {
			return true
		}
		switch bare(x) {
		case "", "at", "on", "in", "v", "ve", "o", "the", "and", "a", "around", "kolem", "next", "this", "příští", "pristi":
			continue
		}
		return timely(x)
	}
	return false
}

var (
	rangeRe = regexp.MustCompile(`^\d{1,2}(?::\d{2})?[-–]\d{1,2}(?::\d{2})?$`)
	zoneRe  = regexp.MustCompile(`^(?:UTC|GMT|CET|CEST|[ECMP][SD]T|BST)$`)
)

// refines reports a word right after a time that changes it: "Friday | za týden", "tomorrow | half
// past 5pm", "17:00 | UTC", "tomorrow | 9-10".
func refines(word string) bool {
	switch bare(word) {
	case "za", "půl", "pul", "čtvrt", "ctvrt", "tři", "tri", "třičtvrtě", "half", "quarter", "past", "after", "before", "until", "po", "před", "pred", "od", "do":
		return true
	}
	return rangeRe.MatchString(bare(word)) || zoneRe.MatchString(strings.Trim(word, ",:;()"))
}

// endsTimely reports that the text after a leading time ends with another one ("tomorrow | to pay
// at 17:00"), unless a word such as "due" makes it clearly a part of the message.
func endsTimely(w []string, parses func([]string) bool) bool {
	for n := 1; n < len(w); n++ {
		last := n == len(w)-1
		if parses(w[n:]) || last && timely(w[n]) && !numberRe.MatchString(bare(w[n])) {
			return !marker(w[n-1])
		}
	}
	return false
}

// bareHour reports a closing "v 8": as likely a part of the message ("ship v 8") as a time.
func bareHour(w []string) bool {
	return len(w) == 2 && bare(w[0]) == "v" && regexp.MustCompile(`^\d{1,2}$`).MatchString(bare(w[1]))
}

// atNumber reports an hour Baton does not read ("to pay at 8"): the morning or the evening is meant,
// and another time must not be taken instead.
func atNumber(w []string) bool {
	for i := 1; i < len(w); i++ {
		switch bare(w[i-1]) {
		case "at", "v", "ve":
			if numberRe.MatchString(bare(w[i])) {
				return true
			}
		}
	}
	return false
}

// marker reports a word that makes the time after it a part of the message: "the report due Friday".
func marker(word string) bool {
	switch bare(word) {
	case "due", "by", "until", "till", "before", "after", "from", "since", "deadline", "for", "of", "last", "this",
		"every", "each", "and", "or", "expires", "ends", "starts", "do", "od", "před", "pred", "po", "termín",
		"termin", "splatnost", "splatností", "končí", "konci", "každý", "kazdy", "každou", "kazdou", "za":
		return true
	}
	return false
}
