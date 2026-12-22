package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

func (a *App) listChats(w http.ResponseWriter, r *http.Request) {
	list, err := a.store.List()
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	jsonOut(w, list)
}

func (a *App) searchChats(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	limit := 0
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}
	results, err := a.store.Search(q, limit)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	jsonOut(w, results)
}

func (a *App) getChat(w http.ResponseWriter, r *http.Request) {
	b, v, err := a.store.GetWithVersion(r.PathValue("id"))
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	w.Header().Set("ETag", v)
	w.Header().Set("Content-Type", "application/json")
	w.Write(b)
}

func (a *App) putChat(w http.ResponseWriter, r *http.Request) {
	b, ok := readBody(w, r, 256<<20)
	if !ok {
		return
	}
	v, err := a.store.PutIf(r.PathValue("id"), b, r.Header.Get("If-Match"))
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	w.Header().Set("ETag", v)
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) deleteChat(w http.ResponseWriter, r *http.Request) {
	if err := a.store.Delete(r.PathValue("id")); err != nil {
		writeStoreErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type exportChat struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Model    string `json:"model"`
	Provider string `json:"provider"`
	Created  int64  `json:"created"`
	System   string `json:"system"`
	Messages []struct {
		Role     string `json:"role"`
		Content  string `json:"content"`
		Thinking string `json:"thinking"`
		Model    string `json:"model"`
		Provider string `json:"provider"`
		Created  int64  `json:"created"`
		Sources  []struct {
			Title string `json:"title"`
			URL   string `json:"url"`
		} `json:"sources"`
		Attachments []struct {
			Name string `json:"name"`
		} `json:"attachments"`
	} `json:"messages"`
}

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9 _.-]+`)

func (a *App) exportChat(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	b, err := a.store.Get(id)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	var c exportChat
	if err := json.Unmarshal(b, &c); err != nil {
		jsonErr(w, http.StatusInternalServerError, "chat file is unreadable: "+err.Error())
		return
	}
	// No leading/trailing dots: ".." would become a hidden dotfile like "...md".
	name := strings.Trim(strings.TrimSpace(unsafeName.ReplaceAllString(c.Title, "")), ". ")
	if name == "" {
		name = id
	}
	disposition := func(ext string) string {
		if v := mime.FormatMediaType("attachment", map[string]string{"filename": name + ext}); v != "" {
			return v
		}
		return "attachment"
	}
	switch r.URL.Query().Get("format") {
	case "json":
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Disposition", disposition(".json"))
		w.Write(b)
	case "txt":
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Content-Disposition", disposition(".txt"))
		for _, m := range c.Messages {
			fmt.Fprintf(w, "%s:\n%s\n\n", strings.ToUpper(m.Role), m.Content)
		}
	default:
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		w.Header().Set("Content-Disposition", disposition(".md"))
		io.WriteString(w, a.chatMarkdown(&c, r.URL.Query().Get("thinking") == "1"))
	}
}

func (a *App) providerName(id string) string {
	if id == "" {
		id = "ollama"
	}
	if c, ok := a.reg.Config(id); ok {
		return c.Name
	}
	return id
}

// The helpers below keep titles, names and links from an imported or scraped
// chat from breaking out of the Markdown around them. Message text is Markdown
// by design and is exported as it is.

var mdEscaper = strings.NewReplacer(`\`, `\\`, "`", "\\`", `[`, `\[`, `]`, `\]`, `<`, `\<`, `>`, `\>`)

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// mdText is s as plain text on one line.
func mdText(s string) string { return mdEscaper.Replace(oneLine(s)) }

// mdCode is s as an inline code span, fenced by more backticks than s contains.
func mdCode(s string) string {
	s = oneLine(s)
	fence := "`"
	for strings.Contains(s, fence) {
		fence += "`"
	}
	if strings.HasPrefix(s, "`") || strings.HasSuffix(s, "`") || s == "" {
		s = " " + s + " "
	}
	return fence + s + fence
}

var mdURLEscaper = strings.NewReplacer("(", "%28", ")", "%29", " ", "%20", "<", "%3C", ">", "%3E", `\`, "%5C")

// mdURL returns raw as a link destination if it is an http(s) address.
func mdURL(raw string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", false
	}
	return mdURLEscaper.Replace(u.String()), true
}

func (a *App) chatMarkdown(c *exportChat, withThinking bool) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "# %s\n\n", mdText(c.Title))
	fmt.Fprintf(&sb, "_Model: %s (%s) · Exported %s_\n\n", mdText(c.Model), mdText(a.providerName(c.Provider)), time.Now().Format("Jan 2, 2006 3:04 PM"))
	if strings.TrimSpace(c.System) != "" {
		fmt.Fprintf(&sb, "> **System prompt:** %s\n\n", strings.ReplaceAll(c.System, "\n", "\n> "))
	}
	for _, m := range c.Messages {
		who := "You"
		if m.Role == "assistant" {
			who = "Assistant"
			if m.Model != "" {
				who += " (" + mdText(m.Model)
				if m.Provider != "" && m.Provider != "ollama" {
					who += " · " + mdText(a.providerName(m.Provider))
				}
				who += ")"
			}
		}
		fmt.Fprintf(&sb, "---\n\n### %s\n\n", who)
		for _, at := range m.Attachments {
			fmt.Fprintf(&sb, "📎 %s\n\n", mdCode(at.Name))
		}
		if withThinking && m.Thinking != "" {
			fmt.Fprintf(&sb, "<details><summary>Thinking</summary>\n\n%s\n\n</details>\n\n", m.Thinking)
		}
		sb.WriteString(m.Content + "\n\n")
		if len(m.Sources) > 0 {
			sb.WriteString("**Sources:**\n")
			for i, s := range m.Sources {
				title := mdText(s.Title)
				if link, ok := mdURL(s.URL); ok {
					if title == "" {
						title = mdText(s.URL)
					}
					fmt.Fprintf(&sb, "%d. [%s](%s)\n", i+1, title, link)
				} else { // not a web address: show it, don't link it
					fmt.Fprintf(&sb, "%d. %s %s\n", i+1, title, mdCode(s.URL))
				}
			}
			sb.WriteString("\n")
		}
	}
	return sb.String()
}

func (a *App) exportAll(w http.ResponseWriter, r *http.Request) {
	list, err := a.store.List()
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	ver, _ := json.Marshal(version)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": "Guanaco-export-" + time.Now().Format("2006-01-02") + ".json"}))
	io.WriteString(w, `{"app":"Guanaco","version":`+string(ver)+`,"chats":[`)
	first := true
	for _, m := range list {
		b, err := a.store.Get(m.ID)
		if err != nil || !json.Valid(b) { // one bad file must not spoil the whole export
			log.Printf("export: skipping chat %s (unreadable or not valid JSON: %v)", m.ID, err)
			continue
		}
		if !first {
			io.WriteString(w, ",")
		}
		first = false
		w.Write(b)
	}
	io.WriteString(w, "]}")
}

// eachChat calls fn for every chat in an import file without holding the whole
// payload in memory: it accepts {"chats":[...]}, a bare [...] array, or a
// single chat object, and decodes one chat at a time.
func eachChat(r io.Reader, fn func(json.RawMessage)) error {
	br := bufio.NewReader(r)
	var first byte
	for {
		b, err := br.ReadByte()
		if err == io.EOF {
			return errors.New("the file is empty")
		}
		if err != nil {
			return err
		}
		if b == ' ' || b == '\t' || b == '\r' || b == '\n' {
			continue
		}
		first = b
		br.UnreadByte()
		break
	}
	dec := json.NewDecoder(br)
	items := func() error { // positioned just after '['
		for dec.More() {
			var raw json.RawMessage
			if err := dec.Decode(&raw); err != nil {
				return err
			}
			fn(raw)
		}
		_, err := dec.Token() // ']'
		return err
	}
	switch first {
	case '[':
		if _, err := dec.Token(); err != nil {
			return err
		}
		return items()
	case '{':
		if _, err := dec.Token(); err != nil {
			return err
		}
		rest := map[string]json.RawMessage{} // fields of a single chat object
		wrapped := false
		for dec.More() {
			t, err := dec.Token()
			if err != nil {
				return err
			}
			key, _ := t.(string)
			if key == "chats" && !wrapped {
				t2, err := dec.Token()
				if err != nil {
					return err
				}
				if d, ok := t2.(json.Delim); ok {
					if d != '[' {
						return errors.New(`"chats" must be an array`)
					}
					wrapped = true
					if err := items(); err != nil {
						return err
					}
					continue
				}
				rest[key], _ = json.Marshal(t2) // a scalar: just an ordinary field
				continue
			}
			var raw json.RawMessage
			if err := dec.Decode(&raw); err != nil {
				return err
			}
			rest[key] = raw
		}
		if _, err := dec.Token(); err != nil { // '}'
			return err
		}
		if !wrapped {
			b, _ := json.Marshal(rest)
			fn(b)
		}
		return nil
	}
	return errors.New("not a chat export")
}

// currentChats maps each stored chat's ID to when it was last updated.
func (a *App) currentChats() (map[string]int64, error) {
	list, err := a.store.List()
	if err != nil {
		return nil, err
	}
	current := make(map[string]int64, len(list))
	for _, m := range list {
		current[m.ID] = m.Updated
	}
	return current, nil
}

type mergeResult int

const (
	mergeImported mergeResult = iota
	mergeSkipped
	mergeFailed
)

// mergeChat is the rule shared by import and restore: never overwrite a copy of
// a chat that is newer than (or as new as) the incoming one, unless overwrite
// is set. current is kept up to date, so a repeated ID in one file is judged
// against what was just written. load is only called if the chat is wanted.
func (a *App) mergeChat(current map[string]int64, id string, updated int64, overwrite bool, load func() ([]byte, error)) mergeResult {
	if cu, ok := current[id]; ok && !overwrite && cu >= updated {
		return mergeSkipped
	}
	raw, err := load()
	if err == nil {
		err = a.store.Put(id, raw)
	}
	if err != nil {
		log.Printf("import: chat %q not saved: %v", id, err)
		return mergeFailed
	}
	current[id] = updated
	return mergeImported
}

func (a *App) importChats(w http.ResponseWriter, r *http.Request) {
	// Without the list, newer chats could be overwritten, so give up.
	current, err := a.currentChats()
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "could not list current chats: "+err.Error())
		return
	}
	var count [3]int // indexed by mergeResult
	err = eachChat(http.MaxBytesReader(w, r.Body, 512<<20), func(raw json.RawMessage) {
		var m ChatMeta
		if json.Unmarshal(raw, &m) != nil || m.ID == "" {
			return
		}
		count[a.mergeChat(current, m.ID, m.Updated, false, func() ([]byte, error) { return raw, nil })]++
	})
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			jsonErr(w, http.StatusRequestEntityTooLarge, "import file is too large")
		} else {
			jsonErr(w, http.StatusBadRequest, fmt.Sprintf("could not read the import file (%d chats imported before the error): %v", count[mergeImported], err))
		}
		return
	}
	jsonOut(w, map[string]int{"imported": count[mergeImported], "skipped": count[mergeSkipped], "failed": count[mergeFailed]})
}
