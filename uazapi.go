package main

// Rotas compatíveis com o formato da uazapi (uazapiGO v2), para sistemas que já
// falavam com a uazapi só trocarem a URL e o token.
//
// Autenticação igual à da uazapi:
//   - cabeçalho "token": chave da instância (a mesma do painel da WhatsAPI).
//     Também aceita o token principal (API_TOKEN); nesse caso a instância usada é a
//     do cabeçalho/parâmetro "instance", a FALLBACK_INSTANCE ou a única conectada.
//   - cabeçalho "admintoken": token principal (API_TOKEN), para criar e listar instâncias.
//
// Tudo aqui é adicional: as rotas próprias e as da Evolution/WaDuck continuam iguais.
// O webhook no formato uazapi é guardado à parte (tabela api_uaz_webhooks) e não
// substitui o webhook normal da instância.

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"

	"github.com/skip2/go-qrcode"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func (a *API) registerUazapi(mux *http.ServeMux) {
	// Envio
	mux.HandleFunc("POST /send/text", a.uazInst(a.uazSendText))
	mux.HandleFunc("POST /send/media", a.uazInst(a.uazSendMedia))
	mux.HandleFunc("POST /send/location", a.uazInst(a.uazSendLocation))
	mux.HandleFunc("POST /send/menu", a.uazInst(a.uazSendMenu))
	mux.HandleFunc("POST /message/react", a.uazInst(a.uazReact))
	mux.HandleFunc("POST /message/presence", a.uazInst(a.uazPresence))
	mux.HandleFunc("POST /chat/presence", a.uazInst(a.uazPresence)) // nome antigo
	mux.HandleFunc("POST /chat/check", a.uazInst(a.uazCheck))

	// Instância
	mux.HandleFunc("POST /instance/connect", a.uazInst(a.uazConnect))
	mux.HandleFunc("GET /instance/status", a.uazInst(a.uazStatus))
	mux.HandleFunc("POST /instance/disconnect", a.uazInst(a.uazDisconnect))
	mux.HandleFunc("DELETE /instance", a.uazInst(a.uazDelete))

	// Administração (admintoken). POST /instance/create é dividido com a Evolution em uazOrEvo.
	mux.HandleFunc("POST /instance/init", a.uazAdmin(a.uazCreate))
	mux.HandleFunc("GET /instance/all", a.uazAdmin(a.uazAll))

	// Webhook
	mux.HandleFunc("GET /webhook", a.uazInst(a.uazGetWebhook))
	mux.HandleFunc("POST /webhook", a.uazInst(a.uazSetWebhook))
}

// uazOrEvo: POST /instance/create existe nas duas APIs. Quem manda o cabeçalho
// "admintoken" (e não "apikey") é um sistema da uazapi; o resto segue para a Evolution como antes.
func (a *API) uazOrEvo(evo http.HandlerFunc) http.HandlerFunc {
	uaz := a.uazAdmin(a.uazCreate)
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("admintoken") != "" && r.Header.Get("apikey") == "" {
			uaz(w, r)
			return
		}
		evo(w, r)
	}
}

// ---------- autenticação ----------

func uazErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]any{"error": msg})
}

func (a *API) isAdminToken(tok string) bool {
	return tok != "" && subtle.ConstantTimeCompare([]byte(tok), []byte(a.cfg.APIToken)) == 1
}

func (a *API) uazAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimSpace(r.Header.Get("admintoken"))
		if tok == "" {
			tok = strings.TrimSpace(r.Header.Get("token"))
		}
		if !a.isAdminToken(tok) {
			log.Printf("[uazapi] %s %s: admintoken inválido", r.Method, r.URL.Path)
			uazErr(w, http.StatusUnauthorized, "Invalid AdminToken Header")
			return
		}
		next(w, r)
	}
}

func (a *API) uazInst(next instHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimSpace(r.Header.Get("token"))
		if tok == "" {
			tok = strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		}
		if tok == "" {
			tok = r.URL.Query().Get("token")
		}
		inst := a.mgr.ByToken(tok)
		if inst == nil && (a.isAdminToken(tok) || a.isAdminToken(strings.TrimSpace(r.Header.Get("admintoken")))) {
			name := r.Header.Get("instance")
			if name == "" {
				name = r.URL.Query().Get("instance")
			}
			if name != "" {
				inst, _ = a.mgr.Get(name)
			}
			if inst == nil {
				inst = a.mgr.Fallback()
			}
			if inst == nil {
				uazErr(w, http.StatusNotFound, "instance not found: use the instance token in the 'token' header")
				return
			}
		}
		if inst == nil {
			log.Printf("[uazapi] %s %s: token inválido", r.Method, r.URL.Path)
			uazErr(w, http.StatusUnauthorized, "Invalid token")
			return
		}
		rec := &statusRecorder{ResponseWriter: w, code: 200}
		next(rec, r, inst)
		log.Printf("[uazapi] %s %s -> instância %q, resposta %d", r.Method, r.URL.Path, inst.Name, rec.code)
	}
}

// ---------- estado extra (código de pareamento e webhook uazapi) ----------

type uazWebhook struct {
	ID                  string   `json:"id"`
	Enabled             bool     `json:"enabled"`
	URL                 string   `json:"url"`
	Events              []string `json:"events"`
	ExcludeMessages     []string `json:"excludeMessages"`
	AddURLEvents        bool     `json:"addUrlEvents"`
	AddURLTypesMessages bool     `json:"addUrlTypesMessages"`
	BaseURL             string   `json:"baseUrl,omitempty"`
}

type uazState struct {
	paircode string
	webhook  *uazWebhook
}

var (
	uazMu     sync.RWMutex
	uazStates = map[string]*uazState{}
)

func uazGet(name string) *uazState {
	uazMu.Lock()
	defer uazMu.Unlock()
	s := uazStates[name]
	if s == nil {
		s = &uazState{}
		uazStates[name] = s
	}
	return s
}

func uazWebhookOf(name string) *uazWebhook {
	uazMu.RLock()
	defer uazMu.RUnlock()
	if s := uazStates[name]; s != nil && s.webhook != nil {
		c := *s.webhook
		return &c
	}
	return nil
}

// uazLoad cria a tabela e carrega os webhooks no formato uazapi.
func uazLoad(ctx context.Context, m *Manager) error {
	if _, err := m.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS api_uaz_webhooks (
		name   TEXT PRIMARY KEY,
		config TEXT NOT NULL DEFAULT ''
	)`); err != nil {
		return fmt.Errorf("migração api_uaz_webhooks: %w", err)
	}
	rows, err := m.db.QueryContext(ctx, `SELECT name, config FROM api_uaz_webhooks`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name, cfg string
		if err := rows.Scan(&name, &cfg); err != nil {
			return err
		}
		var wh uazWebhook
		if json.Unmarshal([]byte(cfg), &wh) == nil && wh.URL != "" {
			uazGet(name).webhook = &wh
		}
	}
	return rows.Err()
}

func uazSaveWebhook(ctx context.Context, m *Manager, name string, wh *uazWebhook) error {
	if wh == nil {
		if _, err := m.db.ExecContext(ctx, `DELETE FROM api_uaz_webhooks WHERE name = $1`, name); err != nil {
			return err
		}
	} else {
		b, _ := json.Marshal(wh)
		if _, err := m.db.ExecContext(ctx, `DELETE FROM api_uaz_webhooks WHERE name = $1`, name); err != nil {
			return err
		}
		if _, err := m.db.ExecContext(ctx, `INSERT INTO api_uaz_webhooks (name, config) VALUES ($1, $2)`, name, string(b)); err != nil {
			return err
		}
	}
	uazGet(name).webhook = wh
	return nil
}

func uazForget(ctx context.Context, m *Manager, name string) {
	_, _ = m.db.ExecContext(ctx, `DELETE FROM api_uaz_webhooks WHERE name = $1`, name)
	uazMu.Lock()
	delete(uazStates, name)
	uazMu.Unlock()
}

// IDs das mensagens enviadas por estas rotas (para reações e "wasSentByApi").
var uazSent = struct {
	sync.Mutex
	set  map[string]bool
	ring []string
}{set: map[string]bool{}}

func uazMarkSent(id string) {
	uazSent.Lock()
	defer uazSent.Unlock()
	if uazSent.set[id] {
		return
	}
	uazSent.set[id] = true
	uazSent.ring = append(uazSent.ring, id)
	if len(uazSent.ring) > 5000 {
		delete(uazSent.set, uazSent.ring[0])
		uazSent.ring = uazSent.ring[1:]
	}
}

func uazWasSent(id string) bool {
	uazSent.Lock()
	defer uazSent.Unlock()
	return uazSent.set[id]
}

// ---------- objeto Instance da uazapi ----------

func uazStatusName(st InstanceStatus) string {
	switch st.Status {
	case "connected":
		return "connected"
	case "qr", "connecting":
		return "connecting"
	default:
		return "disconnected"
	}
}

func qrDataURL(qr string) string {
	if qr == "" {
		return ""
	}
	png, err := qrcode.Encode(qr, qrcode.Medium, 512)
	if err != nil {
		return ""
	}
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(png)
}

func uazInstance(inst *Instance) map[string]any {
	st := inst.Status()
	status := uazStatusName(st)
	qr, pair := "", ""
	if status == "connecting" {
		qr = qrDataURL(inst.QR(0))
		pair = uazGet(inst.Name).paircode
		if pair == "" {
			pair = st.PairCode
		}
	}
	return map[string]any{
		"id":                   inst.Name,
		"token":                st.Token,
		"status":               status,
		"paircode":             pair,
		"qrcode":               qr,
		"name":                 inst.Name,
		"profileName":          st.PushName,
		"profilePicUrl":        "",
		"isBusiness":           false,
		"plataform":            "",
		"systemName":           "whatsapi",
		"owner":                st.Phone,
		"lastDisconnectReason": st.LastError,
		"currentTime":          time.Now().UTC().Format(time.RFC3339),
	}
}

func uazJID(inst *Instance) any {
	cli := inst.Client()
	if !cli.IsLoggedIn() || cli.Store.ID == nil {
		return nil
	}
	id := *cli.Store.ID
	return map[string]any{"user": id.User, "agent": id.RawAgent, "device": id.Device, "server": id.Server}
}

// ---------- instância ----------

func (a *API) uazCreate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name string `json:"name"`
	}
	if err := decode(r, &body); err != nil {
		uazErr(w, 400, err.Error())
		return
	}
	inst, err := a.mgr.Create(r.Context(), body.Name, "")
	switch {
	case errors.Is(err, ErrExists):
		uazErr(w, 409, "instance name already in use")
		return
	case errors.Is(err, ErrInvalidName):
		uazErr(w, 400, err.Error())
		return
	case err != nil:
		uazErr(w, 500, err.Error())
		return
	}
	log.Printf("[uazapi] instância %q criada", inst.Name)
	writeJSON(w, 200, map[string]any{
		"response":  "Instance created successfully",
		"instance":  uazInstance(inst),
		"connected": false,
		"loggedIn":  false,
		"name":      inst.Name,
		"token":     inst.Token(),
	})
}

func (a *API) uazAll(w http.ResponseWriter, r *http.Request) {
	list := a.mgr.List()
	out := make([]map[string]any, 0, len(list))
	for _, st := range list {
		if inst, err := a.mgr.Get(st.Name); err == nil {
			out = append(out, uazInstance(inst))
		}
	}
	writeJSON(w, 200, out)
}

func (a *API) uazConnect(w http.ResponseWriter, r *http.Request, inst *Instance) {
	var body struct {
		Phone string `json:"phone"`
	}
	if r.ContentLength != 0 {
		_ = decode(r, &body)
	}
	cli := inst.Client()
	if !cli.IsLoggedIn() {
		if phone := onlyDigits(body.Phone); phone != "" {
			code, err := inst.PairCode(r.Context(), phone)
			if err != nil {
				uazErr(w, 500, err.Error())
				return
			}
			uazGet(inst.Name).paircode = code
		} else {
			uazGet(inst.Name).paircode = ""
			if err := inst.Connect(); err != nil {
				uazErr(w, 500, err.Error())
				return
			}
			inst.QR(8 * time.Second)
		}
	}
	writeJSON(w, 200, map[string]any{
		"connected": cli.IsConnected(),
		"loggedIn":  cli.IsLoggedIn(),
		"jid":       uazJID(inst),
		"instance":  uazInstance(inst),
	})
}

func (a *API) uazStatus(w http.ResponseWriter, r *http.Request, inst *Instance) {
	cli := inst.Client()
	writeJSON(w, 200, map[string]any{
		"instance": uazInstance(inst),
		"status": map[string]any{
			"connected": cli.IsConnected(),
			"loggedIn":  cli.IsLoggedIn(),
			"jid":       uazJID(inst),
		},
	})
}

func (a *API) uazDisconnect(w http.ResponseWriter, r *http.Request, inst *Instance) {
	if err := inst.Logout(r.Context()); err != nil {
		uazErr(w, 500, err.Error())
		return
	}
	uazGet(inst.Name).paircode = ""
	writeJSON(w, 200, map[string]any{
		"instance": uazInstance(inst),
		"response": "Disconnected",
		"info":     "The device has been successfully disconnected from WhatsApp. A new QR code will be required for the next connection.",
	})
}

func (a *API) uazDelete(w http.ResponseWriter, r *http.Request, inst *Instance) {
	if err := a.mgr.Delete(r.Context(), inst.Name); err != nil {
		uazErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{
		"response": "Instance Deleted",
		"info":     "O dispositivo foi desconectado com sucesso e a instância foi removida do banco de dados.",
	})
}

// ---------- envio ----------

func onlyDigits(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, s)
}

// callNative chama um handler nativo da WhatsAPI e devolve o código e o JSON da resposta.
func callNative(h instHandler, r *http.Request, inst *Instance, body map[string]any) (int, map[string]any) {
	r2 := r.Clone(r.Context())
	r2.Body = jsonBody(body)
	r2.ContentLength = -1
	rec := httptest.NewRecorder()
	h(rec, r2, inst)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// parseMentions aceita "5511...,5511..." ou ["5511...", ...].
func parseMentions(v any) []string {
	var out []string
	switch m := v.(type) {
	case string:
		for _, p := range strings.Split(m, ",") {
			if p = strings.TrimSpace(p); p != "" {
				out = append(out, p)
			}
		}
	case []any:
		for _, p := range m {
			if s, ok := p.(string); ok && s != "" {
				out = append(out, s)
			}
		}
	}
	return out
}

func uazMsgID(id string) string {
	if i := strings.LastIndex(id, ":"); i >= 0 {
		return id[i+1:]
	}
	return id
}

// uazTyping mostra "digitando..." (ou "gravando...") durante o atraso pedido.
func uazTyping(ctx context.Context, inst *Instance, number string, delayMs int, media types.ChatPresenceMedia) {
	if delayMs <= 0 {
		return
	}
	if delayMs > 120000 {
		delayMs = 120000
	}
	cli := inst.Client()
	if jid, err := resolveJID(ctx, cli, number); err == nil {
		_ = cli.SendChatPresence(ctx, jid, types.ChatPresenceComposing, media)
		defer func() { _ = cli.SendChatPresence(context.Background(), jid, types.ChatPresencePaused, media) }()
	}
	select {
	case <-time.After(time.Duration(delayMs) * time.Millisecond):
	case <-ctx.Done():
	}
}

// uazReply converte a resposta nativa {id,to,timestamp} no objeto Message da uazapi.
func uazReply(w http.ResponseWriter, inst *Instance, code int, out map[string]any, msgType, text string, content any) {
	if code >= 400 {
		msg, _ := out["error"].(string)
		if msg == "" {
			msg = http.StatusText(code)
		}
		if code == http.StatusConflict || code == http.StatusBadGateway {
			code = 500
		}
		uazErr(w, code, msg)
		return
	}
	id, _ := out["id"].(string)
	to, _ := out["to"].(string)
	ts, _ := out["timestamp"].(float64)
	uazMarkSent(id)
	owner := inst.Status().Phone
	if content == nil {
		content = text
	}
	writeJSON(w, 200, map[string]any{
		"id":               owner + ":" + id,
		"messageid":        id,
		"chatid":           to,
		"sender":           owner + "@" + types.DefaultUserServer,
		"fromMe":           true,
		"isGroup":          strings.HasSuffix(to, "@"+types.GroupServer),
		"messageType":      msgType,
		"messageTimestamp": int64(ts) * 1000,
		"status":           "Sent",
		"text":             text,
		"content":          content,
		"owner":            owner,
		"wasSentByApi":     true,
		"response":         map[string]any{"status": "success", "message": "Message sent successfully"},
	})
}

func (a *API) uazSendText(w http.ResponseWriter, r *http.Request, inst *Instance) {
	var body struct {
		Number   string `json:"number"`
		Text     string `json:"text"`
		ReplyID  string `json:"replyid"`
		Mentions any    `json:"mentions"`
		Delay    int    `json:"delay"`
	}
	if err := decode(r, &body); err != nil {
		uazErr(w, 400, err.Error())
		return
	}
	if body.Number == "" || body.Text == "" {
		uazErr(w, 400, "Missing number or text")
		return
	}
	if !inst.Client().IsLoggedIn() {
		uazErr(w, 500, "WhatsApp client is not connected")
		return
	}
	uazTyping(r.Context(), inst, body.Number, body.Delay, types.ChatPresenceMediaText)
	code, out := callNative(a.sendText, r, inst, map[string]any{
		"to": body.Number, "text": body.Text, "quotedId": uazMsgID(body.ReplyID), "mentions": parseMentions(body.Mentions),
	})
	uazReply(w, inst, code, out, "ExtendedTextMessage", body.Text, nil)
}

func (a *API) uazSendMedia(w http.ResponseWriter, r *http.Request, inst *Instance) {
	var body struct {
		Number   string `json:"number"`
		Type     string `json:"type"`
		File     string `json:"file"`
		Text     string `json:"text"`
		Caption  string `json:"caption"` // alguns sistemas mandam caption
		DocName  string `json:"docName"`
		Mimetype string `json:"mimetype"`
		ReplyID  string `json:"replyid"`
		Delay    int    `json:"delay"`
	}
	if err := decode(r, &body); err != nil {
		uazErr(w, 400, err.Error())
		return
	}
	if body.Number == "" || body.File == "" {
		uazErr(w, 400, "Missing number, type or file")
		return
	}
	if !inst.Client().IsLoggedIn() {
		uazErr(w, 500, "WhatsApp client is not connected")
		return
	}
	if body.Text == "" {
		body.Text = body.Caption
	}
	typ, ptt, msgType := "", false, ""
	switch strings.ToLower(body.Type) {
	case "image":
		typ, msgType = "image", "ImageMessage"
	case "video", "videoplay", "ptv":
		typ, msgType = "video", "VideoMessage"
	case "document":
		typ, msgType = "document", "DocumentMessage"
	case "audio", "myaudio":
		typ, msgType = "audio", "AudioMessage"
	case "ptt":
		typ, ptt, msgType = "audio", true, "AudioMessage"
	case "sticker":
		typ, msgType = "sticker", "StickerMessage"
	case "":
		msgType = "MediaMessage" // a WhatsAPI descobre o tipo pelo arquivo
	default:
		uazErr(w, 400, "invalid type: use image, video, document, audio, ptt or sticker")
		return
	}
	presence := types.ChatPresenceMediaText
	if ptt {
		presence = types.ChatPresenceMediaAudio
	}
	uazTyping(r.Context(), inst, body.Number, body.Delay, presence)
	native := map[string]any{
		"to": body.Number, "type": typ, "caption": body.Text, "fileName": body.DocName,
		"mimetype": body.Mimetype, "ptt": ptt, "quotedId": uazMsgID(body.ReplyID),
	}
	if strings.HasPrefix(body.File, "http://") || strings.HasPrefix(body.File, "https://") {
		native["url"] = body.File
	} else {
		native["base64"] = body.File
	}
	code, out := callNative(a.sendMedia, r, inst, native)
	uazReply(w, inst, code, out, msgType, body.Text, map[string]any{"caption": body.Text, "mimetype": body.Mimetype, "fileName": body.DocName})
}

func (a *API) uazSendLocation(w http.ResponseWriter, r *http.Request, inst *Instance) {
	var body struct {
		Number    string  `json:"number"`
		Name      string  `json:"name"`
		Address   string  `json:"address"`
		Latitude  float64 `json:"latitude"`
		Longitude float64 `json:"longitude"`
		Delay     int     `json:"delay"`
	}
	if err := decode(r, &body); err != nil {
		uazErr(w, 400, err.Error())
		return
	}
	if body.Number == "" {
		uazErr(w, 400, "Missing number")
		return
	}
	if !inst.Client().IsLoggedIn() {
		uazErr(w, 500, "WhatsApp client is not connected")
		return
	}
	uazTyping(r.Context(), inst, body.Number, body.Delay, types.ChatPresenceMediaText)
	code, out := callNative(a.sendLocation, r, inst, map[string]any{
		"to": body.Number, "latitude": body.Latitude, "longitude": body.Longitude, "name": body.Name, "address": body.Address,
	})
	uazReply(w, inst, code, out, "LocationMessage", body.Name, map[string]any{
		"degreesLatitude": body.Latitude, "degreesLongitude": body.Longitude, "name": body.Name, "address": body.Address,
	})
}

// uazSendMenu: enquete (poll) usa a enquete do WhatsApp. Botões e listas são enviados como
// mensagem interativa de verdade (uazbuttons.go); se o WhatsApp recusar, viram texto numerado.
func (a *API) uazSendMenu(w http.ResponseWriter, r *http.Request, inst *Instance) {
	var body struct {
		Number          string `json:"number"`
		Type            string `json:"type"`
		Text            string `json:"text"`
		FooterText      string `json:"footerText"`
		ListButton      string `json:"listButton"`
		Choices         []any  `json:"choices"`
		SelectableCount int    `json:"selectableCount"`
		Delay           int    `json:"delay"`
		Format          string `json:"format"` // variante do envio de botões (testes)
	}
	if err := decode(r, &body); err != nil {
		uazErr(w, 400, err.Error())
		return
	}
	if body.Number == "" || body.Text == "" || len(body.Choices) == 0 {
		uazErr(w, 400, "Missing number, text or choices")
		return
	}
	cli := inst.Client()
	if !cli.IsLoggedIn() {
		uazErr(w, 500, "WhatsApp client is not connected")
		return
	}
	choices := parseMenuChoices(body.Choices)
	var opts []string
	for _, c := range choices {
		if !c.Section {
			opts = append(opts, c.Text)
		}
	}
	if len(opts) == 0 {
		uazErr(w, 400, "Missing choices")
		return
	}
	uazTyping(r.Context(), inst, body.Number, body.Delay, types.ChatPresenceMediaText)
	typ := strings.ToLower(body.Type)
	if typ == "poll" {
		jid, err := resolveJID(r.Context(), cli, body.Number)
		if err != nil {
			uazErr(w, 400, err.Error())
			return
		}
		resp, err := cli.SendMessage(r.Context(), jid, cli.BuildPollCreation(body.Text, opts, body.SelectableCount))
		if err != nil {
			uazErr(w, 500, err.Error())
			return
		}
		uazReply(w, inst, 200, map[string]any{"id": resp.ID, "to": jid.String(), "timestamp": float64(resp.Timestamp.Unix())},
			"PollCreationMessage", body.Text, map[string]any{"name": body.Text, "options": opts})
		return
	}
	if (typ == "button" || typ == "list") && interactiveEnabled() {
		jid, err := resolveJID(r.Context(), cli, body.Number)
		if err != nil {
			uazErr(w, 400, err.Error())
			return
		}
		var msg = buildButtonsMessage(body.Text, body.FooterText, choices)
		if typ == "list" {
			msg = buildListMessage(body.Text, body.FooterText, body.ListButton, choices)
		}
		resp, err := sendInteractive(r.Context(), cli, jid, msg, body.Format)
		if err == nil {
			log.Printf("[uazapi] %s interativo enviado para %s (id %s)", typ, jid, resp.ID)
			uazReply(w, inst, 200, map[string]any{"id": resp.ID, "to": jid.String(), "timestamp": float64(resp.Timestamp.Unix())},
				"InteractiveMessage", body.Text, map[string]any{"text": body.Text, "choices": opts})
			return
		}
		log.Printf("[uazapi] WhatsApp recusou o %s interativo (%v); enviando como texto numerado", typ, err)
	}
	text := numberedMenuText(body.Text, body.FooterText, opts)
	code, out := callNative(a.sendText, r, inst, map[string]any{"to": body.Number, "text": text})
	uazReply(w, inst, code, out, "ExtendedTextMessage", text, nil)
}

func (a *API) uazReact(w http.ResponseWriter, r *http.Request, inst *Instance) {
	var body struct {
		Number string `json:"number"`
		Text   string `json:"text"`
		ID     string `json:"id"`
	}
	if err := decode(r, &body); err != nil {
		uazErr(w, 400, err.Error())
		return
	}
	if body.ID == "" {
		uazErr(w, 400, "Missing Id in Payload")
		return
	}
	if body.Number == "" {
		uazErr(w, 400, "Missing number in Payload")
		return
	}
	id := uazMsgID(body.ID)
	code, out := callNative(a.sendReaction, r, inst, map[string]any{
		"to": body.Number, "messageId": id, "emoji": body.Text, "fromMe": uazWasSent(id),
	})
	uazReply(w, inst, code, out, "ReactionMessage", body.Text, map[string]any{"text": body.Text, "key": map[string]any{"id": id}})
}

func (a *API) uazPresence(w http.ResponseWriter, r *http.Request, inst *Instance) {
	var body struct {
		Number   string `json:"number"`
		Presence string `json:"presence"`
		Delay    int    `json:"delay"`
	}
	if err := decode(r, &body); err != nil {
		uazErr(w, 400, err.Error())
		return
	}
	cli := inst.Client()
	if !cli.IsLoggedIn() {
		uazErr(w, 500, "WhatsApp client is not connected")
		return
	}
	jid, err := resolveJID(r.Context(), cli, body.Number)
	if err != nil {
		uazErr(w, 400, "Número inválido ou tipo de presença inválido")
		return
	}
	state, media := types.ChatPresenceComposing, types.ChatPresenceMediaText
	switch body.Presence {
	case "composing":
	case "recording":
		media = types.ChatPresenceMediaAudio
	case "paused", "available", "unavailable":
		state = types.ChatPresencePaused
	default:
		uazErr(w, 400, "Número inválido ou tipo de presença inválido")
		return
	}
	if err := cli.SendChatPresence(r.Context(), jid, state, media); err != nil {
		uazErr(w, 500, "Erro ao enviar presença")
		return
	}
	if state == types.ChatPresenceComposing && body.Delay > 0 {
		d := min(body.Delay, 300000)
		go func() {
			time.Sleep(time.Duration(d) * time.Millisecond)
			_ = cli.SendChatPresence(context.Background(), jid, types.ChatPresencePaused, media)
		}()
	}
	writeJSON(w, 200, map[string]any{"response": "Chat presence sent successfully"})
}

func (a *API) uazCheck(w http.ResponseWriter, r *http.Request, inst *Instance) {
	var body struct {
		Numbers []string `json:"numbers"`
	}
	if err := decode(r, &body); err != nil || len(body.Numbers) == 0 {
		uazErr(w, 400, "Missing numbers in payload")
		return
	}
	cli := inst.Client()
	if !cli.IsLoggedIn() {
		uazErr(w, 500, "WhatsApp client is not connected")
		return
	}
	out := make([]map[string]any, 0, len(body.Numbers))
	var phones []string
	for _, n := range body.Numbers {
		if strings.Contains(n, "@") {
			out = append(out, map[string]any{"query": n, "jid": n, "lid": "", "isInWhatsapp": true, "verifiedName": "", "groupName": ""})
			continue
		}
		phones = append(phones, "+"+onlyDigits(n))
	}
	if len(phones) > 0 {
		res, err := cli.IsOnWhatsApp(r.Context(), phones)
		if err != nil {
			uazErr(w, 500, err.Error())
			return
		}
		for _, x := range res {
			item := map[string]any{"query": strings.TrimPrefix(x.Query, "+"), "jid": "", "lid": "", "isInWhatsapp": x.IsIn, "verifiedName": "", "groupName": ""}
			if x.IsIn {
				item["jid"] = x.JID.String()
			}
			if x.VerifiedName != nil && x.VerifiedName.Details != nil {
				item["verifiedName"] = x.VerifiedName.Details.GetVerifiedName()
			}
			out = append(out, item)
		}
	}
	writeJSON(w, 200, out)
}

// ---------- webhook ----------

func (a *API) uazGetWebhook(w http.ResponseWriter, r *http.Request, inst *Instance) {
	wh := uazWebhookOf(inst.Name)
	if wh == nil {
		writeJSON(w, 200, []any{})
		return
	}
	writeJSON(w, 200, []any{wh})
}

func (a *API) uazSetWebhook(w http.ResponseWriter, r *http.Request, inst *Instance) {
	var body struct {
		ID                  string   `json:"id"`
		Action              string   `json:"action"`
		URL                 string   `json:"url"`
		Enabled             *bool    `json:"enabled"`
		Events              []string `json:"events"`
		ExcludeMessages     []string `json:"excludeMessages"`
		AddURLEvents        bool     `json:"addUrlEvents"`
		AddURLTypesMessages bool     `json:"addUrlTypesMessages"`
	}
	if err := decode(r, &body); err != nil {
		uazErr(w, 400, err.Error())
		return
	}
	if body.Action == "delete" {
		if err := uazSaveWebhook(r.Context(), a.mgr, inst.Name, nil); err != nil {
			uazErr(w, 500, err.Error())
			return
		}
		log.Printf("[uazapi] webhook removido da instância %q", inst.Name)
		writeJSON(w, 200, []any{})
		return
	}
	if body.URL == "" {
		uazErr(w, 400, "url is required")
		return
	}
	scheme := "https"
	if p := r.Header.Get("X-Forwarded-Proto"); p != "" {
		scheme = p
	} else if r.TLS == nil && isLocalRequest(r) {
		scheme = "http"
	}
	wh := &uazWebhook{
		ID:                  "wh_" + inst.Name,
		Enabled:             body.Enabled == nil || *body.Enabled,
		URL:                 body.URL,
		Events:              body.Events,
		ExcludeMessages:     body.ExcludeMessages,
		AddURLEvents:        body.AddURLEvents,
		AddURLTypesMessages: body.AddURLTypesMessages,
		BaseURL:             scheme + "://" + r.Host,
	}
	if wh.Events == nil {
		wh.Events = []string{}
	}
	if wh.ExcludeMessages == nil {
		wh.ExcludeMessages = []string{}
	}
	if err := uazSaveWebhook(r.Context(), a.mgr, inst.Name, wh); err != nil {
		uazErr(w, 500, err.Error())
		return
	}
	log.Printf("[uazapi] webhook da instância %q: %s (eventos %v)", inst.Name, wh.URL, wh.Events)
	writeJSON(w, 200, []any{wh})
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if strings.EqualFold(x, s) {
			return true
		}
	}
	return false
}

// uazEvent é chamado para cada evento do WhatsApp; só faz algo se a instância
// tiver um webhook no formato uazapi configurado.
func (i *Instance) uazEvent(rawEvt any) {
	if m, ok := rawEvt.(*events.Message); ok {
		if id, text, ok := interactiveReply(m.Message); ok {
			log.Printf("[botão] %s: clique de %s em %q (id %q)", i.Name, m.Info.Sender.ToNonAD(), text, id)
		} else if br := m.Message.GetButtonsResponseMessage(); br != nil {
			log.Printf("[botão] %s: clique de %s em %q (id %q)", i.Name, m.Info.Sender.ToNonAD(), br.GetSelectedDisplayText(), br.GetSelectedButtonID())
		}
	}
	wh := uazWebhookOf(i.Name)
	if wh == nil || !wh.Enabled || wh.URL == "" {
		return
	}
	switch evt := rawEvt.(type) {
	case *events.Message:
		go i.uazSendMessageEvent(wh, evt)
	case *events.Connected, *events.Disconnected, *events.LoggedOut, *events.PairSuccess:
		var state string
		switch rawEvt.(type) {
		case *events.Connected, *events.PairSuccess:
			state = "connected"
		case *events.LoggedOut:
			state = "loggedOut"
		default:
			state = "disconnected"
		}
		go func() {
			time.Sleep(300 * time.Millisecond) // deixa o status interno atualizar
			i.uazPost(wh, "connection", "", map[string]any{
				"instance": uazInstance(i),
				"type":     state,
			})
		}()
	case *events.Receipt:
		state := "Delivered"
		switch evt.Type {
		case types.ReceiptTypeRead, types.ReceiptTypeReadSelf:
			state = "Read"
		case types.ReceiptTypePlayed, types.ReceiptTypePlayedSelf:
			state = "Played"
		case types.ReceiptTypeDelivered:
		default:
			return
		}
		i.uazPost(wh, "messages_update", "", map[string]any{
			"type":  "ReadReceipt",
			"state": state,
			"event": map[string]any{
				"Chat":       evt.Chat.String(),
				"Sender":     evt.Sender.ToNonAD().String(),
				"IsFromMe":   evt.IsFromMe,
				"IsGroup":    evt.IsGroup,
				"MessageIDs": evt.MessageIDs,
				"Timestamp":  evt.Timestamp.UTC().Format(time.RFC3339),
				"Type":       state,
			},
		})
	}
}

func (i *Instance) uazPost(wh *uazWebhook, eventType, msgType string, extra map[string]any) {
	if len(wh.Events) > 0 && !contains(wh.Events, eventType) {
		return
	}
	url := strings.TrimRight(wh.URL, "/")
	if wh.AddURLEvents {
		url += "/" + eventType
	}
	if wh.AddURLTypesMessages && msgType != "" {
		url += "/" + msgType
	}
	payload := map[string]any{
		"EventType":    eventType,
		"event":        eventType,
		"BaseUrl":      wh.BaseURL,
		"instanceName": i.Name,
		"owner":        i.Status().Phone,
		"token":        i.Token(),
	}
	for k, v := range extra {
		payload[k] = v
	}
	i.mgr.webhooks.Send(url, payload)
}

var uazMsgTypes = map[string]string{
	"image": "ImageMessage", "video": "VideoMessage", "audio": "AudioMessage", "document": "DocumentMessage",
	"sticker": "StickerMessage", "location": "LocationMessage", "contact": "ContactMessage",
	"reaction": "ReactionMessage", "button_reply": "ButtonsResponseMessage", "list_reply": "ListResponseMessage",
}

func (i *Instance) uazSendMessageEvent(wh *uazWebhook, evt *events.Message) {
	info := evt.Info
	wasSent := info.IsFromMe && uazWasSent(info.ID)
	ex := wh.ExcludeMessages
	if (contains(ex, "wasSentByApi") && wasSent) || (contains(ex, "wasNotSentByApi") && !wasSent) ||
		(contains(ex, "fromMeYes") && info.IsFromMe) || (contains(ex, "fromMeNo") && !info.IsFromMe) ||
		(contains(ex, "isGroupYes") && info.IsGroup) || (contains(ex, "isGroupNo") && !info.IsGroup) {
		return
	}
	d := i.messagePayload(evt) // mesmo conteúdo do webhook normal (inclui base64 se ativado)
	typ, _ := d["type"].(string)
	text, _ := d["text"].(string)
	caption, _ := d["caption"].(string)

	chat := info.Chat.ToNonAD()
	sender := info.Sender.ToNonAD()
	senderPN, senderLID := sender, types.JID{}
	if sender.Server == types.HiddenUserServer {
		senderLID = sender
		if !info.SenderAlt.IsEmpty() {
			senderPN = info.SenderAlt.ToNonAD()
		}
	} else if !info.SenderAlt.IsEmpty() {
		senderLID = info.SenderAlt.ToNonAD()
	}
	// Em conversas individuais, prefere o número de telefone ao @lid.
	if !info.IsGroup && chat.Server == types.HiddenUserServer && senderPN.Server == types.DefaultUserServer && !info.IsFromMe {
		chat = senderPN
	}

	msgType := "Conversation"
	if m := evt.Message; m.GetExtendedTextMessage() != nil {
		msgType = "ExtendedTextMessage"
	} else if m.GetInteractiveResponseMessage() != nil {
		msgType = "InteractiveResponseMessage"
	} else if m.GetPollUpdateMessage() != nil {
		msgType = "PollUpdateMessage"
	} else if t, ok := uazMsgTypes[typ]; ok {
		msgType = t
	} else if typ == "other" {
		msgType = "Unknown"
	}

	var content any = text
	mediaType, kind := "", "text"
	switch typ {
	case "image", "video", "audio", "document", "sticker":
		kind, mediaType = "media", typ
		if typ == "audio" && d["ptt"] == true {
			mediaType = "ptt"
		}
		c := map[string]any{"mimetype": d["mimetype"], "caption": caption}
		for _, k := range []string{"fileName", "seconds", "ptt", "base64", "mediaError"} {
			if v, ok := d[k]; ok {
				c[k] = v
			}
		}
		content = c
		text = caption
	case "location":
		content = map[string]any{"degreesLatitude": d["latitude"], "degreesLongitude": d["longitude"], "name": d["name"], "address": d["address"]}
	case "contact":
		content = map[string]any{"displayName": d["displayName"], "vcard": d["vcard"]}
		text, _ = d["displayName"].(string)
	case "reaction":
		text, _ = d["emoji"].(string)
		content = map[string]any{"text": text, "key": map[string]any{"id": d["reactedId"]}}
	}
	quoted, _ := d["quotedId"].(string)
	buttonID := ""
	if v, ok := d["buttonId"].(string); ok {
		buttonID = v
	} else if v, ok := d["rowId"].(string); ok {
		buttonID = v
	}
	owner := i.Status().Phone
	message := map[string]any{
		"id":               owner + ":" + info.ID,
		"messageid":        info.ID,
		"chatid":           chat.String(),
		"sender":           sender.String(),
		"sender_pn":        senderPN.String(),
		"sender_lid":       "",
		"senderName":       info.PushName,
		"isGroup":          info.IsGroup,
		"fromMe":           info.IsFromMe,
		"messageType":      msgType,
		"type":             kind,
		"mediaType":        mediaType,
		"source":           "",
		"messageTimestamp": info.Timestamp.UnixMilli(),
		"status":           "Delivered",
		"text":             text,
		"content":          content,
		"quoted":           quoted,
		"edited":           "",
		"reaction":         "",
		"buttonOrListid":   buttonID,
		"owner":            owner,
		"wasSentByApi":     wasSent,
		"fileURL":          "",
	}
	if !senderLID.IsEmpty() {
		message["sender_lid"] = senderLID.String()
	}
	if typ == "reaction" {
		message["reaction"] = d["reactedId"]
	}
	name := info.PushName
	if info.IsGroup || info.IsFromMe {
		name = ""
	}
	chatObj := map[string]any{
		"id":         chat.String(),
		"wa_chatid":  chat.String(),
		"wa_isGroup": info.IsGroup,
		"wa_name":    name,
		"name":       name,
		"phone":      "",
		"owner":      owner,
	}
	if chat.Server == types.DefaultUserServer {
		chatObj["phone"] = chat.User
	}
	i.uazPost(wh, "messages", msgType, map[string]any{"message": message, "chat": chatObj})
}
