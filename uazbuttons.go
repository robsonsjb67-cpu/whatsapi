package main

// Botões e listas interativos de verdade (mensagem "native flow" do WhatsApp).
//
// O WhatsApp só mostra esses botões se a mensagem for acompanhada de um nó extra
// <biz> igual ao que o WhatsApp Business oficial manda. Não é documentado: pode não
// aparecer em alguns aparelhos (iPhone, WhatsApp Web) e pode parar de funcionar com
// atualizações do WhatsApp. Por isso, se o WhatsApp recusar, quem chama cai para texto numerado.
// Para desligar e mandar sempre texto: INTERACTIVE_BUTTONS=false no .env.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

func interactiveEnabled() bool {
	return !strings.EqualFold(env("INTERACTIVE_BUTTONS", "true"), "false")
}

type menuChoice struct {
	Text, ID, Description string
	Kind                  string // reply | url | call | copy
	Section               bool   // título de seção (listas)
}

// parseMenuChoices entende o formato da uazapi:
//
//	"Confirmar|confirmar"          botão de resposta (id = confirmar)
//	"Site|https://exemplo.com"     botão de link
//	"Ligar|call:+5511999999999"    botão de ligar
//	"Copiar|copy:CUPOM10"          botão de copiar
//	"[Seção]"                      título de seção (listas)
//	"Item|id|descrição"            item de lista
//
// e também objetos {"id","text"/"title","description"}.
func parseMenuChoices(raw []any) []menuChoice {
	var out []menuChoice
	for _, c := range raw {
		var ch menuChoice
		switch v := c.(type) {
		case string:
			s := strings.TrimSpace(v)
			if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
				out = append(out, menuChoice{Text: strings.TrimSpace(s[1 : len(s)-1]), Section: true})
				continue
			}
			parts := strings.SplitN(s, "|", 3)
			ch.Text = strings.TrimSpace(parts[0])
			if len(parts) > 1 {
				ch.ID = strings.TrimSpace(parts[1])
			}
			if len(parts) > 2 {
				ch.Description = strings.TrimSpace(parts[2])
			}
		case map[string]any:
			ch.Text, _ = v["text"].(string)
			if ch.Text == "" {
				ch.Text, _ = v["title"].(string)
			}
			if ch.Text == "" {
				ch.Text, _ = v["displayText"].(string)
			}
			ch.ID, _ = v["id"].(string)
			ch.Description, _ = v["description"].(string)
			if u, _ := v["url"].(string); u != "" {
				ch.ID = u
			}
		}
		if ch.Text == "" {
			continue
		}
		ch.Kind = "reply"
		low := strings.ToLower(ch.ID)
		switch {
		case strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://"):
			ch.Kind = "url"
		case strings.HasPrefix(low, "call:"):
			ch.Kind, ch.ID = "call", strings.TrimSpace(ch.ID[5:])
		case strings.HasPrefix(low, "copy:"):
			ch.Kind, ch.ID = "copy", strings.TrimSpace(ch.ID[5:])
		}
		if ch.ID == "" {
			ch.ID = ch.Text
		}
		out = append(out, ch)
	}
	return out
}

func numberedMenuText(text, footer string, opts []string) string {
	var sb strings.Builder
	sb.WriteString(text)
	sb.WriteString("\n")
	for i, o := range opts {
		fmt.Fprintf(&sb, "\n*%d.* %s", i+1, o)
	}
	if footer != "" {
		sb.WriteString("\n\n_" + footer + "_")
	}
	return sb.String()
}

func jsonString(v any) *string {
	b, _ := json.Marshal(v)
	return proto.String(string(b))
}

func interactiveBase(text, footer string, buttons []*waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton) *waE2E.Message {
	im := &waE2E.InteractiveMessage{
		Header: &waE2E.InteractiveMessage_Header{Title: proto.String(""), HasMediaAttachment: proto.Bool(false)},
		Body:   &waE2E.InteractiveMessage_Body{Text: proto.String(text)},
		InteractiveMessage: &waE2E.InteractiveMessage_NativeFlowMessage_{NativeFlowMessage: &waE2E.InteractiveMessage_NativeFlowMessage{
			Buttons:           buttons,
			MessageParamsJSON: proto.String("{}"),
		}},
	}
	if footer != "" {
		im.Footer = &waE2E.InteractiveMessage_Footer{Text: proto.String(footer)}
	}
	return &waE2E.Message{
		InteractiveMessage: im,
		MessageContextInfo: &waE2E.MessageContextInfo{
			DeviceListMetadata:        &waE2E.DeviceListMetadata{},
			DeviceListMetadataVersion: proto.Int32(2),
		},
	}
}

// buildButtonsMessage monta até 10 botões (resposta, link, ligar, copiar).
func buildButtonsMessage(text, footer string, choices []menuChoice) *waE2E.Message {
	var buttons []*waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton
	for _, c := range choices {
		if c.Section || len(buttons) >= 10 {
			continue
		}
		var name string
		var params map[string]any
		switch c.Kind {
		case "url":
			name, params = "cta_url", map[string]any{"display_text": c.Text, "url": c.ID, "merchant_url": c.ID}
		case "call":
			name, params = "cta_call", map[string]any{"display_text": c.Text, "phone_number": c.ID}
		case "copy":
			name, params = "cta_copy", map[string]any{"display_text": c.Text, "copy_code": c.ID, "id": c.ID}
		default:
			name, params = "quick_reply", map[string]any{"display_text": c.Text, "id": c.ID}
		}
		buttons = append(buttons, &waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton{
			Name: proto.String(name), ButtonParamsJSON: jsonString(params),
		})
	}
	return interactiveBase(text, footer, buttons)
}

// buildListMessage monta uma lista (um botão que abre as opções, com seções).
func buildListMessage(text, footer, listButton string, choices []menuChoice) *waE2E.Message {
	if listButton == "" {
		listButton = "Ver opções"
	}
	type row struct {
		Title       string `json:"title"`
		Description string `json:"description,omitempty"`
		ID          string `json:"id"`
	}
	type section struct {
		Title string `json:"title"`
		Rows  []row  `json:"rows"`
	}
	var sections []*section
	for _, c := range choices {
		if c.Section {
			sections = append(sections, &section{Title: c.Text})
			continue
		}
		if len(sections) == 0 {
			sections = append(sections, &section{Title: ""})
		}
		s := sections[len(sections)-1]
		s.Rows = append(s.Rows, row{Title: c.Text, Description: c.Description, ID: c.ID})
	}
	var clean []*section
	for _, s := range sections {
		if len(s.Rows) > 0 {
			clean = append(clean, s)
		}
	}
	params := map[string]any{"title": listButton, "sections": clean}
	return interactiveBase(text, footer, []*waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton{{
		Name: proto.String("single_select"), ButtonParamsJSON: jsonString(params),
	}})
}

// sendInteractive envia com o nó <biz> que faz o WhatsApp mostrar os botões.
// format escolhe a variante do envio (padrão BUTTONS_FORMAT ou "f": a que aparece e deixa tocar, nos testes):
//
//	a: interactive + <biz> completo (quality_control) + <bot biz_bot=1>
//	b: igual ao a, sem o <bot>
//	c: interactive dentro de viewOnceMessage + <biz> simples + <bot>
//	d: interactive + <biz> simples (sem quality_control) + <bot>
//	e: ButtonsMessage antigo (o whatsmeow põe o <biz> sozinho)
//	f: viewOnce + <biz> completo, sem <bot>;  g: viewOnce + <biz> simples, sem <bot>;  h: viewOnce + <biz> completo + <bot>
func sendInteractive(ctx context.Context, cli *whatsmeow.Client, to types.JID, msg *waE2E.Message, format ...string) (whatsmeow.SendResponse, error) {
	f := strings.ToLower(env("BUTTONS_FORMAT", "f"))
	if len(format) > 0 && format[0] != "" {
		f = strings.ToLower(format[0])
	}
	interactive := waBinary.Node{
		Tag:   "interactive",
		Attrs: waBinary.Attrs{"type": "native_flow", "v": "1"},
		Content: []waBinary.Node{{
			Tag:   "native_flow",
			Attrs: waBinary.Attrs{"v": "9", "name": "mixed"},
		}},
	}
	simpleBiz := waBinary.Node{Tag: "biz", Content: []waBinary.Node{interactive}}
	decision := make([]byte, 20)
	_, _ = rand.Read(decision)
	fullBiz := waBinary.Node{
		Tag: "biz",
		Attrs: waBinary.Attrs{
			"actual_actors":   "2",
			"host_storage":    "2",
			"privacy_mode_ts": strconv.FormatInt(time.Now().Unix(), 10),
		},
		Content: []waBinary.Node{
			interactive,
			{
				Tag:   "quality_control",
				Attrs: waBinary.Attrs{"decision_id": hex.EncodeToString(decision), "source_type": "third_party"},
				Content: []waBinary.Node{{
					Tag:   "decision_source",
					Attrs: waBinary.Attrs{"value": "df"},
				}},
			},
		},
	}
	bot := to.Server == types.DefaultUserServer || to.Server == types.HiddenUserServer
	var nodes []waBinary.Node
	switch f {
	case "b":
		nodes, bot = []waBinary.Node{fullBiz}, false
	case "c":
		msg = &waE2E.Message{ViewOnceMessage: &waE2E.FutureProofMessage{Message: msg}}
		nodes = []waBinary.Node{simpleBiz}
	case "d":
		nodes = []waBinary.Node{simpleBiz}
	case "e":
		msg = legacyButtons(msg)
		nodes = nil
	case "f": // viewOnce + <biz> completo, sem <bot>
		msg = &waE2E.Message{ViewOnceMessage: &waE2E.FutureProofMessage{Message: msg}}
		nodes, bot = []waBinary.Node{fullBiz}, false
	case "g": // viewOnce + <biz> simples, sem <bot>
		msg = &waE2E.Message{ViewOnceMessage: &waE2E.FutureProofMessage{Message: msg}}
		nodes, bot = []waBinary.Node{simpleBiz}, false
	case "h": // viewOnce + <biz> completo + <bot>
		msg = &waE2E.Message{ViewOnceMessage: &waE2E.FutureProofMessage{Message: msg}}
		nodes = []waBinary.Node{fullBiz}
	case "a":
		nodes = []waBinary.Node{fullBiz}
	default: // "f"
		msg = &waE2E.Message{ViewOnceMessage: &waE2E.FutureProofMessage{Message: msg}}
		nodes, bot = []waBinary.Node{fullBiz}, false
	}
	if bot {
		nodes = append(nodes, waBinary.Node{Tag: "bot", Attrs: waBinary.Attrs{"biz_bot": "1"}})
	}
	extra := whatsmeow.SendRequestExtra{}
	if len(nodes) > 0 {
		extra.AdditionalNodes = &nodes
	}
	return cli.SendMessage(ctx, to, msg, extra)
}

// legacyButtons converte os botões de resposta para o ButtonsMessage antigo.
func legacyButtons(msg *waE2E.Message) *waE2E.Message {
	im := msg.GetInteractiveMessage()
	bm := &waE2E.ButtonsMessage{
		ContentText: proto.String(im.GetBody().GetText()),
		FooterText:  proto.String(im.GetFooter().GetText()),
		HeaderType:  waE2E.ButtonsMessage_EMPTY.Enum(),
	}
	for _, b := range im.GetNativeFlowMessage().GetButtons() {
		var p map[string]any
		_ = json.Unmarshal([]byte(b.GetButtonParamsJSON()), &p)
		id, _ := p["id"].(string)
		txt, _ := p["display_text"].(string)
		if txt == "" {
			txt, _ = p["title"].(string)
		}
		bm.Buttons = append(bm.Buttons, &waE2E.ButtonsMessage_Button{
			ButtonID:   proto.String(id),
			ButtonText: &waE2E.ButtonsMessage_Button_ButtonText{DisplayText: proto.String(txt)},
			Type:       waE2E.ButtonsMessage_Button_RESPONSE.Enum(),
		})
	}
	return &waE2E.Message{ButtonsMessage: bm}
}

// interactiveReply lê o clique num botão ou lista: devolve o id e o texto do botão.
func interactiveReply(msg *waE2E.Message) (id, text string, ok bool) {
	ir := msg.GetInteractiveResponseMessage()
	if ir == nil {
		return "", "", false
	}
	text = ir.GetBody().GetText()
	if nf := ir.GetNativeFlowResponseMessage(); nf != nil {
		var p map[string]any
		if json.Unmarshal([]byte(nf.GetParamsJSON()), &p) == nil {
			if v, ok := p["id"].(string); ok {
				id = v
			} else if v, ok := p["selectedRowId"].(string); ok {
				id = v
			}
			if text == "" {
				text, _ = p["display_text"].(string)
			}
			if t, ok := p["title"].(string); ok && text == "" {
				text = t
			}
		}
	}
	return id, text, true
}

// ---------- formato Evolution: /message/sendButtons e /message/sendList ----------

func (a *API) registerEvolutionButtons(mux *http.ServeMux) {
	for _, p := range []string{"", "/v1"} {
		mux.HandleFunc("POST "+p+"/message/sendButtons/{name}", a.auth(a.evoInstance(a.evoSendButtons)))
		mux.HandleFunc("POST "+p+"/message/sendList/{name}", a.auth(a.evoInstance(a.evoSendList)))
	}
}

func (a *API) evoSendInteractive(w http.ResponseWriter, r *http.Request, inst *Instance, number string, msg *waE2E.Message, fallback string) {
	cli := inst.Client()
	if !cli.IsLoggedIn() {
		evoErr(w, 500, "Connection Closed")
		return
	}
	jid, err := resolveJID(r.Context(), cli, number)
	if err != nil {
		evoErr(w, 400, map[string]any{"exists": false, "number": number, "error": err.Error()})
		return
	}
	var resp whatsmeow.SendResponse
	sent := false
	if interactiveEnabled() {
		if resp, err = sendInteractive(r.Context(), cli, jid, msg); err == nil {
			sent = true
		} else {
			log.Printf("[evolution] WhatsApp recusou os botões (%v); enviando como texto numerado", err)
		}
	}
	if !sent {
		if resp, err = cli.SendMessage(r.Context(), jid, &waE2E.Message{Conversation: proto.String(fallback)}); err != nil {
			evoErr(w, 500, err.Error())
			return
		}
	}
	writeJSON(w, 201, map[string]any{
		"key":              map[string]any{"remoteJid": jid.String(), "fromMe": true, "id": resp.ID},
		"messageTimestamp": resp.Timestamp.Unix(),
		"status":           "PENDING",
		"interactive":      sent,
	})
}

func (a *API) evoSendButtons(w http.ResponseWriter, r *http.Request, inst *Instance) {
	var body struct {
		Number      string `json:"number"`
		Title       string `json:"title"`
		Description string `json:"description"`
		Footer      string `json:"footer"`
		Buttons     []struct {
			Type        string `json:"type"` // reply | url | call | copy
			DisplayText string `json:"displayText"`
			ID          string `json:"id"`
			URL         string `json:"url"`
			PhoneNumber string `json:"phoneNumber"`
			CopyCode    string `json:"copyCode"`
		} `json:"buttons"`
	}
	if err := decode(r, &body); err != nil {
		evoErr(w, 400, err.Error())
		return
	}
	if body.Number == "" || len(body.Buttons) == 0 {
		evoErr(w, 400, "number e buttons são obrigatórios")
		return
	}
	text := body.Description
	if body.Title != "" {
		text = "*" + body.Title + "*\n" + body.Description
	}
	var choices []menuChoice
	var opts []string
	for _, b := range body.Buttons {
		c := menuChoice{Text: b.DisplayText, ID: b.ID, Kind: "reply"}
		switch strings.ToLower(b.Type) {
		case "url":
			c.Kind, c.ID = "url", b.URL
		case "call":
			c.Kind, c.ID = "call", b.PhoneNumber
		case "copy":
			c.Kind, c.ID = "copy", b.CopyCode
		}
		if c.ID == "" {
			c.ID = c.Text
		}
		choices = append(choices, c)
		opts = append(opts, c.Text)
	}
	a.evoSendInteractive(w, r, inst, body.Number, buildButtonsMessage(text, body.Footer, choices), numberedMenuText(text, body.Footer, opts))
}

func (a *API) evoSendList(w http.ResponseWriter, r *http.Request, inst *Instance) {
	var body struct {
		Number      string `json:"number"`
		Title       string `json:"title"`
		Description string `json:"description"`
		FooterText  string `json:"footerText"`
		ButtonText  string `json:"buttonText"`
		Sections    []struct {
			Title string `json:"title"`
			Rows  []struct {
				Title       string `json:"title"`
				Description string `json:"description"`
				RowID       string `json:"rowId"`
			} `json:"rows"`
		} `json:"sections"`
	}
	if err := decode(r, &body); err != nil {
		evoErr(w, 400, err.Error())
		return
	}
	if body.Number == "" || len(body.Sections) == 0 {
		evoErr(w, 400, "number e sections são obrigatórios")
		return
	}
	text := body.Description
	if body.Title != "" {
		text = "*" + body.Title + "*\n" + body.Description
	}
	var choices []menuChoice
	var opts []string
	for _, s := range body.Sections {
		choices = append(choices, menuChoice{Text: s.Title, Section: true})
		for _, row := range s.Rows {
			id := row.RowID
			if id == "" {
				id = row.Title
			}
			choices = append(choices, menuChoice{Text: row.Title, ID: id, Description: row.Description, Kind: "reply"})
			opts = append(opts, row.Title)
		}
	}
	a.evoSendInteractive(w, r, inst, body.Number, buildListMessage(text, body.FooterText, body.ButtonText, choices), numberedMenuText(text, body.FooterText, opts))
}
