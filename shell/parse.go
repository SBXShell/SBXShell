package shell

import (
	"fmt"
	"math/rand"
	"strconv"
	"strings"
	"time"
)

// Word is one command argument. Value is the text after quote and caret
// processing; Raw keeps double quotes but not carets, for the child command
// line.
type Word struct {
	Value string
	Raw   string
}

// Redir is one redirection. Kind is "<", ">", ">>", or "dup". For "dup",
// TargetHandle is the destination handle.
type Redir struct {
	Kind         string
	Handle       int
	Target       string
	TargetHandle int
}

// Command is one simple command with its words and redirections.
type Command struct {
	Words  []Word
	Redirs []Redir
}

func (*Command) isNode() {}

// Pipeline joins simple commands with pipes. Each stage is a *Command.
type Pipeline struct {
	Stages []*Command
}

func (*Pipeline) isNode() {}

// Group is a one-line parenthesised sequence with optional redirection.
type Group struct {
	Seq    *Sequence
	Redirs []Redir
}

func (*Group) isNode() {}

// Sequence is a list of nodes joined by &, &&, or ||. Op is the operator that
// connects the previous item to this one; it is empty for the first item.
type Item struct {
	Op   string
	Node Node
}

// Sequence is the parsed form of one command line.
type Sequence struct {
	Items []Item
}

// Node is a command, pipeline, or group.
type Node interface {
	isNode()
}

type parser struct {
	s string
	i int
}

// Parse parses one expanded command line.
func Parse(line string) (*Sequence, error) {
	p := &parser{s: line}
	seq, err := p.parseSequence(false)
	if err != nil {
		return nil, err
	}
	p.skipSpaces()
	if !p.eof() {
		return nil, p.syntaxf("unexpected %q", string(p.peek()))
	}
	return seq, nil
}

func (p *parser) syntaxf(format string, a ...any) error {
	return fmt.Errorf("syntax error at column %d: %s", p.i+1, fmt.Sprintf(format, a...))
}

func (p *parser) eof() bool { return p.i >= len(p.s) }
func (p *parser) peek() byte {
	if p.eof() {
		return 0
	}
	return p.s[p.i]
}
func (p *parser) skipSpaces() {
	for !p.eof() && (p.s[p.i] == ' ' || p.s[p.i] == '\t') {
		p.i++
	}
}

func (p *parser) parseSequence(inGroup bool) (*Sequence, error) {
	seq := &Sequence{}
	op := ""
	for {
		p.skipSpaces()
		if p.eof() {
			if op != "" {
				return nil, p.syntaxf("expected a command after %s", op)
			}
			break
		}
		if inGroup && p.peek() == ')' {
			if op != "" {
				return nil, p.syntaxf("expected a command after %s", op)
			}
			break
		}
		if p.peek() == '&' || p.peek() == '|' {
			return nil, p.syntaxf("unexpected operator %q", string(p.peek()))
		}
		node, err := p.parsePipeline(inGroup)
		if err != nil {
			return nil, err
		}
		if node == nil {
			if op != "" {
				// "cmd & rem ..." is valid: the comment consumes the rest.
				break
			}
			break
		}
		seq.Items = append(seq.Items, Item{Op: op, Node: node})
		op = ""
		p.skipSpaces()
		if p.eof() || (inGroup && p.peek() == ')') {
			break
		}
		switch {
		case strings.HasPrefix(p.s[p.i:], "&&"):
			op = "&&"
			p.i += 2
		case strings.HasPrefix(p.s[p.i:], "||"):
			op = "||"
			p.i += 2
		case p.peek() == '&':
			op = "&"
			p.i++
		default:
			return nil, p.syntaxf("unexpected %q", string(p.peek()))
		}
	}
	return seq, nil
}

func (p *parser) parsePipeline(inGroup bool) (Node, error) {
	first, err := p.parseNode(inGroup)
	if err != nil || first == nil {
		return first, err
	}
	cmd, ok := first.(*Command)
	if !ok {
		p.skipSpaces()
		if p.isSinglePipe() {
			return nil, p.syntaxf("groups are not supported inside a pipeline")
		}
		return first, nil
	}
	stages := []*Command{cmd}
	for {
		p.skipSpaces()
		if !p.isSinglePipe() {
			break
		}
		p.i++
		next, err := p.parseNode(inGroup)
		if err != nil {
			return nil, err
		}
		if next == nil {
			return nil, p.syntaxf("expected a command after |")
		}
		nc, ok := next.(*Command)
		if !ok {
			return nil, p.syntaxf("only simple commands are supported in pipelines")
		}
		stages = append(stages, nc)
	}
	if len(stages) == 1 {
		return cmd, nil
	}
	return &Pipeline{Stages: stages}, nil
}

func (p *parser) isSinglePipe() bool {
	if p.eof() || p.peek() != '|' {
		return false
	}
	return p.i+1 >= len(p.s) || p.s[p.i+1] != '|'
}

func (p *parser) parseNode(inGroup bool) (Node, error) {
	p.skipSpaces()
	if p.eof() {
		return nil, nil
	}
	if inGroup && p.peek() == ')' {
		return nil, nil
	}
	if p.peek() == '&' || p.peek() == '|' {
		return nil, p.syntaxf("unexpected operator %q", string(p.peek()))
	}
	if p.peek() == '(' {
		return p.parseGroup()
	}
	return p.parseSimpleCommand(inGroup)
}

func (p *parser) parseGroup() (Node, error) {
	p.i++ // (
	seq, err := p.parseSequence(true)
	if err != nil {
		return nil, err
	}
	p.skipSpaces()
	if p.eof() || p.peek() != ')' {
		return nil, p.syntaxf("missing )")
	}
	p.i++
	redirs, err := p.parseRedirs()
	if err != nil {
		return nil, err
	}
	return &Group{Seq: seq, Redirs: redirs}, nil
}

func (p *parser) parseSimpleCommand(inGroup bool) (Node, error) {
	p.skipSpaces()
	if p.peek() == '@' {
		p.i++
		p.skipSpaces()
	}
	if p.atCommentStart() {
		p.i = len(p.s)
		return nil, nil
	}
	cmd := &Command{}
	for {
		p.skipSpaces()
		if p.eof() {
			break
		}
		if inGroup && p.peek() == ')' {
			break
		}
		if p.peek() == '&' || p.peek() == '|' {
			break
		}
		if p.isRedirStart() {
			r, err := p.parseRedir(inGroup)
			if err != nil {
				return nil, err
			}
			cmd.Redirs = append(cmd.Redirs, r)
			continue
		}
		w, ok, err := p.parseWord(inGroup)
		if err != nil {
			return nil, err
		}
		if !ok {
			break
		}
		cmd.Words = append(cmd.Words, w)
	}
	return cmd, nil
}

func (p *parser) atCommentStart() bool {
	rest := p.s[p.i:]
	if strings.HasPrefix(rest, "::") {
		return true
	}
	if len(rest) >= 3 && strings.EqualFold(rest[:3], "rem") {
		if len(rest) == 3 {
			return true
		}
		switch rest[3] {
		case ' ', '\t', '&', '|', ')', '(', '<', '>', ';':
			return true
		}
	}
	return false
}

func (p *parser) isRedirStart() bool {
	if p.eof() {
		return false
	}
	c := p.peek()
	if c == '<' || c == '>' {
		return true
	}
	if c >= '0' && c <= '2' && p.i+1 < len(p.s) {
		n := p.s[p.i+1]
		if n == '<' || n == '>' {
			return true
		}
	}
	return false
}

func (p *parser) parseRedir(inGroup bool) (Redir, error) {
	r := Redir{}
	c := p.peek()
	if c == '<' {
		r.Handle = 0
	} else {
		r.Handle = 1
	}
	if c >= '0' && c <= '2' && p.i+1 < len(p.s) {
		n := p.s[p.i+1]
		if n == '<' || n == '>' {
			r.Handle = int(c - '0')
			p.i++
			c = p.peek()
		}
	}
	if c == '<' {
		if r.Handle != 0 {
			return Redir{}, p.syntaxf("unsupported input redirection handle %d", r.Handle)
		}
		p.i++
		w, err := p.parseRedirTarget(inGroup)
		if err != nil {
			return Redir{}, err
		}
		r.Kind = "<"
		r.Target = w.Value
		return r, nil
	}
	if c != '>' {
		return Redir{}, p.syntaxf("invalid redirection")
	}
	if r.Handle == 0 {
		return Redir{}, p.syntaxf("unsupported output redirection handle 0")
	}
	p.i++
	if !p.eof() && p.peek() == '>' {
		p.i++
		if !p.eof() && p.peek() == '&' {
			return Redir{}, p.syntaxf(">> cannot be used with handle duplication")
		}
		w, err := p.parseRedirTarget(inGroup)
		if err != nil {
			return Redir{}, err
		}
		r.Kind = ">>"
		r.Target = w.Value
		return r, nil
	}
	if !p.eof() && p.peek() == '&' {
		p.i++
		if p.eof() || p.peek() < '0' || p.peek() > '2' {
			return Redir{}, p.syntaxf("expected a handle after >&")
		}
		target := int(p.peek() - '0')
		p.i++
		if target == 0 {
			return Redir{}, p.syntaxf("unsupported redirection target handle 0")
		}
		if target == r.Handle {
			return Redir{}, p.syntaxf("cannot redirect a handle to itself")
		}
		r.Kind = "dup"
		r.TargetHandle = target
		return r, nil
	}
	w, err := p.parseRedirTarget(inGroup)
	if err != nil {
		return Redir{}, err
	}
	r.Kind = ">"
	r.Target = w.Value
	return r, nil
}

func (p *parser) parseRedirTarget(inGroup bool) (Word, error) {
	p.skipSpaces()
	w, ok, err := p.parseWord(inGroup)
	if err != nil {
		return Word{}, err
	}
	if !ok {
		return Word{}, p.syntaxf("expected a redirection target")
	}
	return w, nil
}

func (p *parser) parseRedirs() ([]Redir, error) {
	var out []Redir
	for {
		p.skipSpaces()
		if !p.isRedirStart() {
			return out, nil
		}
		r, err := p.parseRedir(false)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
}

func (p *parser) parseWord(inGroup bool) (Word, bool, error) {
	var value, raw strings.Builder
	inQuote := false
	started := false
	for !p.eof() {
		c := p.s[p.i]
		if inQuote {
			if c == '"' {
				raw.WriteByte('"')
				inQuote = false
				p.i++
				started = true
				continue
			}
			value.WriteByte(c)
			raw.WriteByte(c)
			p.i++
			started = true
			continue
		}
		switch c {
		case '"':
			raw.WriteByte('"')
			inQuote = true
			p.i++
			started = true
		case '^':
			if p.i+1 >= len(p.s) {
				return Word{}, false, p.syntaxf("line ends after ^; multi-line continuation is not supported")
			}
			p.i++
			nc := p.s[p.i]
			value.WriteByte(nc)
			raw.WriteByte(nc)
			p.i++
			started = true
		case ' ', '\t', '&', '|', '<', '>':
			if !started {
				return Word{}, false, nil
			}
			return Word{Value: value.String(), Raw: raw.String()}, true, nil
		case ')':
			if inGroup {
				if !started {
					return Word{}, false, nil
				}
				return Word{Value: value.String(), Raw: raw.String()}, true, nil
			}
			value.WriteByte(c)
			raw.WriteByte(c)
			p.i++
			started = true
		default:
			value.WriteByte(c)
			raw.WriteByte(c)
			p.i++
			started = true
		}
	}
	if inQuote {
		return Word{}, false, p.syntaxf("unterminated double quote")
	}
	if !started {
		return Word{}, false, nil
	}
	return Word{Value: value.String(), Raw: raw.String()}, true, nil
}

type expandContext struct {
	env        *envSet
	cwd        string
	errorLevel int
	now        func() time.Time
	random     func() int
}

func newExpandContext(env *envSet, cwd string, errorLevel int) *expandContext {
	return &expandContext{
		env:        env,
		cwd:        cwd,
		errorLevel: errorLevel,
		now:        time.Now,
		random:     func() int { return rand.Intn(32768) },
	}
}

func (c *expandContext) lookup(name string) (string, bool) {
	if v, ok := c.env.get(name); ok {
		return v, true
	}
	switch strings.ToUpper(name) {
	case "CD":
		return c.cwd, true
	case "ERRORLEVEL":
		return strconv.Itoa(c.errorLevel), true
	case "DATE":
		return c.now().Format("01/02/2006"), true
	case "TIME":
		return c.now().Format("15:04:05.00"), true
	case "RANDOM":
		return strconv.Itoa(c.random()), true
	}
	return "", false
}

// ExpandLine expands %NAME% once, before parsing. Undefined names remain
// literal, and an expanded value is never rescanned.
func ExpandLine(line string, ctx *expandContext) string {
	if !strings.Contains(line, "%") {
		return line
	}
	var b strings.Builder
	b.Grow(len(line))
	for i := 0; i < len(line); {
		if line[i] != '%' {
			b.WriteByte(line[i])
			i++
			continue
		}
		j := strings.IndexByte(line[i+1:], '%')
		if j < 0 {
			b.WriteByte('%')
			i++
			continue
		}
		name := line[i+1 : i+1+j]
		if name == "" {
			b.WriteString("%%")
			i += 2
			continue
		}
		if v, ok := ctx.lookup(name); ok {
			b.WriteString(v)
		} else {
			b.WriteString(line[i : i+j+2])
		}
		i += j + 2
	}
	return b.String()
}
