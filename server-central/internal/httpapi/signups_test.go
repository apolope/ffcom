package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"a3sitsolutions.com/ffcom/server-central/internal/authentik"
	"a3sitsolutions.com/ffcom/server-central/internal/store"
	"a3sitsolutions.com/ffcom/server-central/internal/telegram"
)

func TestSignupValidate(t *testing.T) {
	ok := signupBody{FullName: "  Maria   da Silva ", Username: "Maria.Silva", Email: " Maria@Exemplo.com.br ", Nickname: "Mari", Reason: "Um amigo me indicou\r\n\r\npara jogar"}
	n, problem := ok.validate()
	if problem != nil {
		t.Fatalf("pedido válido recusado: %+v", problem)
	}
	if n.FullName != "Maria da Silva" || n.Username != "maria.silva" || n.Email != "maria@exemplo.com.br" || n.Reason != "Um amigo me indicou\npara jogar" {
		t.Fatalf("normalização errada: %+v", n)
	}

	bad := []signupBody{
		{FullName: "M", Username: "maria", Email: "m@x.com", Nickname: "Mari", Reason: "motivo suficiente"},
		{FullName: "Maria", Username: "ma", Email: "m@x.com", Nickname: "Mari", Reason: "motivo suficiente"},
		{FullName: "Maria", Username: "maria silva", Email: "m@x.com", Nickname: "Mari", Reason: "motivo suficiente"},
		{FullName: "Maria", Username: "maria", Email: "Maria <m@x.com>", Nickname: "Mari", Reason: "motivo suficiente"},
		{FullName: "Maria", Username: "maria", Email: "m@localhost", Nickname: "Mari", Reason: "motivo suficiente"},
		{FullName: "Maria\nX", Username: "maria", Email: "m@x.com", Nickname: "Mari", Reason: "motivo suficiente"},
		{FullName: "Maria", Username: "maria", Email: "m@x.com", Nickname: "M", Reason: "motivo suficiente"},
		{FullName: "Maria", Username: "maria", Email: "m@x.com", Nickname: "Mari", Reason: "curto"},
		{FullName: "Maria", Username: "admin", Email: "m@x.com", Nickname: "Mari", Reason: "motivo suficiente"},
		{FullName: "Maria", Username: "Ad.Min", Email: "m@x.com", Nickname: "Mari", Reason: "motivo suficiente"},
		{FullName: "Maria", Username: "ak_admin", Email: "m@x.com", Nickname: "Mari", Reason: "motivo suficiente"},
		{FullName: "Maria", Email: "m@x.com", Reason: "motivo suficiente"},
	}
	for i, b := range bad {
		if _, problem := b.validate(); problem == nil {
			t.Errorf("caso %d deveria ser recusado: %+v", i, b)
		}
	}

	// Quem já tem conta não informa usuário nem apelido; se vierem, são
	// descartados.
	existing := signupBody{FullName: "Maria", Username: "admin", Email: "m@x.com", Nickname: "x", Reason: "motivo suficiente", ExistingAccount: true}
	n, problem = existing.validate()
	if problem != nil || n.Username != "" || n.Nickname != "" || !n.ExistingAccount {
		t.Fatalf("pedido de quem já tem conta: %+v %+v", problem, n)
	}

	// Idioma é opcional: só os suportados são guardados, o resto vira nil
	// sem recusar o pedido.
	for lang, want := range map[string]string{"en": "en", "pt-BR": "pt-BR", "fr": "", "": "", "pt": ""} {
		b := ok
		b.Language = lang
		n, problem := b.validate()
		if problem != nil || (want == "") != (n.Language == nil) || (n.Language != nil && *n.Language != want) {
			t.Errorf("idioma %q: %+v %v", lang, problem, n.Language)
		}
	}
}

func TestSignupMessageEscapesHTML(t *testing.T) {
	req := store.SignupRequest{ID: "x", FullName: "<b>Ana</b>", Username: "ana", Email: "a@x.com", Nickname: "A&B", Reason: "quero <script>", CreatedAt: time.Now()}
	msg := signupMessage(req)
	if strings.Contains(msg, "<b>Ana</b>") || strings.Contains(msg, "<script>") || !strings.Contains(msg, "A&amp;B") {
		t.Fatalf("mensagem sem escape: %s", msg)
	}
}

// fakeTelegram faz o papel da Bot API: guarda as mensagens enviadas e
// editadas.
type fakeTelegram struct {
	mu     sync.Mutex
	sent   []map[string]any
	edited []map[string]any
	fail   bool
	// onEdit roda uma vez, antes de atender a próxima edição: é a decisão
	// tomada enquanto a edição está a caminho.
	onEdit func()
}

func (f *fakeTelegram) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.mu.Lock()
	if hook := f.onEdit; hook != nil && strings.HasSuffix(r.URL.Path, "/editMessageText") {
		f.onEdit = nil
		f.mu.Unlock()
		hook()
		f.mu.Lock()
	}
	defer f.mu.Unlock()
	if !strings.HasPrefix(r.URL.Path, "/botTOKEN/") {
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"ok":false,"description":"Unauthorized"}`)
		return
	}
	if f.fail {
		w.WriteHeader(http.StatusBadGateway)
		fmt.Fprint(w, `{"ok":false,"description":"fora"}`)
		return
	}
	switch strings.TrimPrefix(r.URL.Path, "/botTOKEN/") {
	case "sendMessage":
		f.sent = append(f.sent, body)
		fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d}}`, 100+len(f.sent))
	case "editMessageText":
		f.edited = append(f.edited, body)
		fmt.Fprint(w, `{"ok":true,"result":{}}`)
	default:
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"ok":false,"description":"Not Found"}`)
	}
}

// fakeAuthentik faz o papel da API do Authentik com um grupo e os usuários
// criados.
type fakeAuthentik struct {
	mu        sync.Mutex
	users     []authentik.User
	members   map[int64]bool
	recovery  []int64
	failEmail bool
	// recoveryLang guarda o Accept-Language de cada e-mail de senha, que é
	// de onde o Authentik tira o idioma do e-mail.
	recoveryLang []string
	// patches conta as tentativas de alterar um usuário, que a role da
	// conta de serviço não permite (o fake responde 403, como o Authentik).
	patches int
	// invitations são os convites existentes (modo convite); invitesCreated
	// e invitesDeleted contam as chamadas. inviteFlow é o pk do flow aceito.
	invitations    []fakeInvitation
	invitesCreated int
	invitesDeleted int
	inviteFlow     string
	// goneForbidden faz o DELETE de convite que não existe mais responder
	// 403 em vez de 404, e
	// goneForbiddenHits conta essas respostas. deleteForbidden responde 403
	// também ao DELETE de convite que existe.
	goneForbidden     bool
	goneForbiddenHits int
	deleteForbidden   bool
	// loseCreate cria o próximo convite e derruba a conexão antes da
	// resposta. requests conta as chamadas à API.
	loseCreate bool
	requests   int
	// loseAddUser põe a próxima conta no grupo e derruba a conexão antes da
	// resposta.
	loseAddUser bool
	// refuseCreate, se não for zero, é o status com que a criação de convite
	// é recusada.
	refuseCreate int
	// hook roda uma vez, antes de atender a próxima chamada que comece com
	// hookOn ("DELETE /stages/"): é o clique concorrente dos testes.
	hookOn string
	hook   func()
}

// during arma hook para rodar no meio da próxima chamada que comece com on.
func (f *fakeAuthentik) during(on string, hook func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hookOn, f.hook = on, hook
}

func (f *fakeAuthentik) runHook(call string) {
	f.mu.Lock()
	hook := f.hook
	if hook == nil || !strings.HasPrefix(call, f.hookOn) {
		f.mu.Unlock()
		return
	}
	f.hook = nil
	f.mu.Unlock()
	hook()
}

// open faz o papel da pessoa abrindo o link sem terminar o flow: o convite
// de uso único some, e nenhuma conta é criada até finish.
func (f *fakeAuthentik) open(t *testing.T, name string) fakeInvitation {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, inv := range f.invitations {
		if inv.Name == name {
			f.invitations = append(f.invitations[:i], f.invitations[i+1:]...)
			return inv
		}
	}
	t.Fatalf("convite %s não existe", name)
	return fakeInvitation{}
}

// finish faz o papel da pessoa que abriu o link de inv e agora define a
// senha: o flow cria a conta com o fixed_data, já em ffcom-users.
func (f *fakeAuthentik) finish(t *testing.T, inv fakeInvitation) authentik.User {
	t.Helper()
	if !inv.guardOK {
		t.Fatalf("convite %s seria negado pela guarda: %s", inv.Name, inv.guardWhy)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	attrs, _ := inv.FixedData["attributes"].(map[string]any)
	u := authentik.User{PK: int64(1000 + len(f.users)), Username: inv.FixedData["username"].(string), Email: inv.FixedData["email"].(string),
		IsActive: true, Type: "internal", Groups: []string{"11111111-1111-1111-1111-111111111111"}, Attributes: attrs}
	f.users = append(f.users, u)
	f.members[u.PK] = true
	return u
}

// fakeInvitation é um convite como o Authentik guarda. guardOK diz se ele
// segue o contrato do convite.
type fakeInvitation struct {
	PK        string
	Name      string
	Expires   time.Time
	FixedData map[string]any
	guardOK   bool
	guardWhy  string
}

// inviteGuard confere o contrato do convite: devolve o que está fora dele,
// ou "".
func inviteGuard(body map[string]any, flow string) string {
	name, _ := body["name"].(string)
	if !strings.HasPrefix(name, "ffcom-signup-") {
		return "name sem prefixo"
	}
	if body["flow"] != flow {
		return "flow errado"
	}
	if body["single_use"] != true {
		return "sem single_use"
	}
	raw, _ := body["expires"].(string)
	expires, err := time.Parse(time.RFC3339, raw)
	if err != nil || expires.After(time.Now().Add(7*24*time.Hour+5*time.Minute)) {
		return "expires inválido: " + raw
	}
	only := func(m map[string]any, keys ...string) bool {
		for k := range m {
			found := false
			for _, want := range keys {
				found = found || k == want
			}
			if !found {
				return false
			}
		}
		return true
	}
	data, _ := body["fixed_data"].(map[string]any)
	if !only(data, "email", "name", "username", "attributes") || data["email"] == nil || data["username"] == nil {
		return "fixed_data fora do contrato"
	}
	attrs, _ := data["attributes"].(map[string]any)
	if !only(attrs, "ffcom_signup_request", "settings") || attrs["ffcom_signup_request"] == nil {
		return "attributes fora do contrato"
	}
	if settings, ok := attrs["settings"].(map[string]any); ok && !only(settings, "locale") {
		return "settings fora do contrato"
	}
	return ""
}

// invitation devolve o convite chamado name, se existir.
func (f *fakeAuthentik) invitation(name string) (fakeInvitation, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, inv := range f.invitations {
		if inv.Name == name {
			return inv, true
		}
	}
	return fakeInvitation{}, false
}

// accept faz o papel da pessoa abrindo o link e definindo a senha em
// seguida.
func (f *fakeAuthentik) accept(t *testing.T, name string) authentik.User {
	t.Helper()
	return f.finish(t, f.open(t, name))
}

// userIndex devolve a posição do usuário pk em f.users, ou -1.
func (f *fakeAuthentik) userIndex(pk int64) int {
	for i, u := range f.users {
		if u.PK == pk {
			return i
		}
	}
	return -1
}

// locale devolve o settings.locale do usuário pk.
func (f *fakeAuthentik) locale(pk int64) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if i := f.userIndex(pk); i >= 0 {
		settings, _ := f.users[i].Attributes["settings"].(map[string]any)
		locale, _ := settings["locale"].(string)
		return locale
	}
	return ""
}

func (f *fakeAuthentik) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.runHook(r.Method + " " + strings.TrimPrefix(r.URL.Path, "/api/v3"))
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests++
	if r.Header.Get("Authorization") != "Bearer ak-token" {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/api/v3")
	switch {
	case r.Method == http.MethodGet && path == "/core/users/":
		// Como a busca livre do Authentik: trecho, sem diferenciar
		// maiúsculas, em nome de usuário, nome ou e-mail.
		term := strings.ToLower(r.URL.Query().Get("search"))
		var results []authentik.User
		for _, u := range f.users {
			if term != "" && (strings.Contains(strings.ToLower(u.Username), term) || strings.Contains(strings.ToLower(u.Email), term)) {
				results = append(results, u)
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"results": results})
	case r.Method == http.MethodGet && path == "/core/groups/":
		json.NewEncoder(w).Encode(map[string]any{"results": []map[string]string{{"pk": "11111111-1111-1111-1111-111111111111", "name": r.URL.Query().Get("name")}}})
	case r.Method == http.MethodPost && path == "/core/users/":
		var body struct {
			Username   string         `json:"username"`
			Name       string         `json:"name"`
			Email      string         `json:"email"`
			Attributes map[string]any `json:"attributes"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		u := authentik.User{PK: int64(len(f.users) + 1), Username: body.Username, Email: body.Email, IsActive: true, Type: "internal", Attributes: body.Attributes}
		u.Attributes["name"] = body.Name
		f.users = append(f.users, u)
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(u)
	case r.Method == http.MethodPost && path == "/core/groups/11111111-1111-1111-1111-111111111111/add_user/":
		var body struct {
			PK int64 `json:"pk"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.members[body.PK] = true
		if f.loseAddUser {
			f.loseAddUser = false
			panic(http.ErrAbortHandler)
		}
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/recovery_email/"):
		var body struct {
			EmailStage    string `json:"email_stage"`
			TokenDuration string `json:"token_duration"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		lang := r.Header.Get("Accept-Language")
		if f.failEmail || body.EmailStage != "stage-uuid" || body.TokenDuration != "days=3" || (lang != "pt-BR" && lang != "en") {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"non_field_errors":["sem fluxo de recuperação"]}`)
			return
		}
		var pk int64
		fmt.Sscanf(strings.TrimPrefix(path, "/core/users/"), "%d", &pk)
		f.recovery = append(f.recovery, pk)
		f.recoveryLang = append(f.recoveryLang, lang)
		w.WriteHeader(http.StatusNoContent)
	case strings.HasPrefix(path, "/core/users/") && (r.Method == http.MethodPatch || r.Method == http.MethodPut):
		// A role ffcom-signup não tem change_user.
		f.patches++
		w.WriteHeader(http.StatusForbidden)
	case r.Method == http.MethodPost && path == "/stages/invitation/invitations/":
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if f.refuseCreate != 0 {
			w.WriteHeader(f.refuseCreate)
			fmt.Fprint(w, `{"detail":"recusado"}`)
			return
		}
		expires, _ := time.Parse(time.RFC3339, fmt.Sprint(body["expires"]))
		data, _ := body["fixed_data"].(map[string]any)
		f.invitesCreated++
		why := inviteGuard(body, f.inviteFlow)
		inv := fakeInvitation{PK: fmt.Sprintf("00000000-0000-4000-8000-%012d", f.invitesCreated), Name: fmt.Sprint(body["name"]),
			Expires: expires, FixedData: data, guardOK: why == "", guardWhy: why}
		f.invitations = append(f.invitations, inv)
		if f.loseCreate {
			f.loseCreate = false
			panic(http.ErrAbortHandler)
		}
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]any{"pk": inv.PK, "name": inv.Name, "expires": inv.Expires, "fixed_data": data})
	case r.Method == http.MethodGet && path == "/stages/invitation/invitations/":
		// Como o Authentik: vencidos ficam fora da lista.
		results := []map[string]any{}
		for _, inv := range f.invitations {
			if (r.URL.Query().Get("name") == "" || inv.Name == r.URL.Query().Get("name")) && inv.Expires.After(time.Now()) {
				results = append(results, map[string]any{"pk": inv.PK, "name": inv.Name, "expires": inv.Expires})
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"results": results})
	case r.Method == http.MethodDelete && strings.HasPrefix(path, "/stages/invitation/invitations/"):
		pk := strings.Trim(strings.TrimPrefix(path, "/stages/invitation/invitations/"), "/")
		for i, inv := range f.invitations {
			if inv.PK == pk && f.deleteForbidden {
				w.WriteHeader(http.StatusForbidden)
				fmt.Fprint(w, `{"detail":"You do not have permission to perform this action."}`)
				return
			}
			if inv.PK == pk {
				f.invitations = append(f.invitations[:i], f.invitations[i+1:]...)
				f.invitesDeleted++
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		// O Authentik pode responder 403 em vez de 404 ao convite que sumiu.
		if f.goneForbidden {
			f.goneForbiddenHits++
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"detail":"You do not have permission to perform this action."}`)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"detail":"Not found."}`)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func TestSignupEndToEnd(t *testing.T) {
	db := openTestStore(t)

	tg := &fakeTelegram{}
	tgSrv := httptest.NewServer(tg)
	t.Cleanup(tgSrv.Close)
	ak := &fakeAuthentik{members: map[int64]bool{}}
	akSrv := httptest.NewServer(ak)
	t.Cleanup(akSrv.Close)

	cfg := SignupConfig{
		Telegram:              telegram.New("TOKEN", "-100123", 42).WithBaseURL(tgSrv.URL),
		Authentik:             authentik.New(akSrv.URL, "ak-token"),
		UsersGroup:            "ffcom-users",
		RecoveryEmailStage:    "stage-uuid",
		RecoveryTokenDuration: "days=3",
		DecisionSecret:        "segredo",
		MaxPerIPPerDay:        3,
		MaxPerHour:            1000,
	}
	public := http.NewServeMux()
	public.Handle("POST /api/signup-requests", handleCreateSignup(db, cfg))
	public.Handle("GET /api/signup-requests/username-available", handleUsernameAvailable(db, cfg))
	internal := NewInternalHandler(db, IdeasConfig{}, cfg)

	suffix := fmt.Sprintf("%d", time.Now().UnixNano()%1_000_000_000)
	// IP único por execução, para o limite por IP não contar pedidos de
	// execuções anteriores no mesmo banco.
	ip := "a-" + suffix
	post := func(body map[string]any) *httptest.ResponseRecorder {
		t.Helper()
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, "/api/signup-requests", bytes.NewReader(raw))
		req.Header.Set("X-Forwarded-For", ip)
		rec := httptest.NewRecorder()
		public.ServeHTTP(rec, req)
		return rec
	}
	signup := func(username, email, website string) *httptest.ResponseRecorder {
		t.Helper()
		return post(map[string]any{
			"fullName": "Maria da Silva", "username": username, "email": email,
			"nickname": "Mari", "reason": "Um amigo me chamou para o servidor", "website": website,
			"language": "en",
		})
	}
	signupExisting := func(email string) *httptest.ResponseRecorder {
		t.Helper()
		return post(map[string]any{
			"fullName": "Bia Souza", "email": email, "existingAccount": true,
			"reason": "Já uso outro serviço da infra e quero o FFCom", "language": "pt-BR",
		})
	}
	decide := func(id, decision, secret string) (int, map[string]any) {
		t.Helper()
		raw, _ := json.Marshal(map[string]string{"decision": decision, "by": "@apolonio"})
		req := httptest.NewRequest(http.MethodPost, "/internal/signup-requests/"+id+"/decision", bytes.NewReader(raw))
		req.Header.Set("X-FFCom-Secret", secret)
		rec := httptest.NewRecorder()
		internal.ServeHTTP(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	lastSent := func() (string, []string) {
		tg.mu.Lock()
		defer tg.mu.Unlock()
		msg := tg.sent[len(tg.sent)-1]
		var data []string
		markup := msg["reply_markup"].(map[string]any)["inline_keyboard"].([]any)[0].([]any)
		for _, b := range markup {
			data = append(data, b.(map[string]any)["callback_data"].(string))
		}
		if msg["message_thread_id"].(float64) != 42 {
			t.Fatalf("mensagem fora do tópico: %v", msg)
		}
		return msg["text"].(string), data
	}
	idFrom := func(data string) string {
		return data[strings.LastIndex(data, ":")+1:]
	}

	userA := "maria" + suffix
	emailA := "maria" + suffix + "@exemplo.com"

	// Robô (honeypot preenchido): parece sucesso, nada vai ao Telegram.
	if rec := signup("robo"+suffix, "robo"+suffix+"@exemplo.com", "http://spam"); rec.Code != http.StatusCreated || len(tg.sent) != 0 {
		t.Fatalf("honeypot: %d, %d mensagens", rec.Code, len(tg.sent))
	}

	// Pedido válido vai ao Telegram com os dois botões.
	if rec := signup(userA, emailA, ""); rec.Code != http.StatusCreated {
		t.Fatalf("cadastro: %d %s", rec.Code, rec.Body.String())
	}
	text, data := lastSent()
	if !strings.Contains(text, userA) || len(data) != 2 || !strings.HasPrefix(data[0], "ffcom-signup:approve:") || !strings.HasPrefix(data[1], "ffcom-signup:reject:") {
		t.Fatalf("mensagem inesperada: %s %v", text, data)
	}
	for _, d := range data {
		if len(d) > 64 {
			t.Fatalf("callback_data passa de 64 bytes: %s", d)
		}
	}
	idA := idFrom(data[0])

	// Mesmo e-mail com pedido em aberto: conflito.
	if rec := signup("outro"+suffix, emailA, ""); rec.Code != http.StatusConflict {
		t.Fatalf("pedido duplicado: %d", rec.Code)
	}

	// Segredo errado não decide nada.
	if code, _ := decide(idA, "approve", "errado"); code != http.StatusUnauthorized {
		t.Fatalf("segredo errado: %d", code)
	}

	// Aprovar cria o usuário com o apelido como nome, põe no grupo e manda o
	// e-mail de senha; a mensagem perde os botões.
	code, out := decide(idA, "approve", "segredo")
	if code != http.StatusOK || out["ok"] != true {
		t.Fatalf("aprovar: %d %v", code, out)
	}
	if len(ak.users) != 1 || ak.users[0].Username != userA || ak.users[0].Attributes["name"] != "Mari" || !ak.members[1] || len(ak.recovery) != 1 {
		t.Fatalf("authentik depois de aprovar: %+v %v %v", ak.users, ak.members, ak.recovery)
	}
	// O idioma do pedido já nasce no usuário, e o e-mail de senha sai nele
	// (pelo Accept-Language da chamada).
	if got := ak.locale(1); got != "en" {
		t.Fatalf("settings.locale do usuário criado: %q", got)
	}
	if len(ak.recoveryLang) != 1 || ak.recoveryLang[0] != "en" {
		t.Fatalf("Accept-Language do e-mail de senha: %v", ak.recoveryLang)
	}
	if len(tg.edited) != 1 || tg.edited[0]["reply_markup"] != nil || !strings.Contains(tg.edited[0]["text"].(string), "Aprovado") {
		t.Fatalf("edição da mensagem: %v", tg.edited)
	}

	// Clicar de novo não cria outra conta.
	if _, out := decide(idA, "approve", "segredo"); out["ok"] != false || !strings.Contains(out["message"].(string), "já aprovado") {
		t.Fatalf("segundo clique: %v", out)
	}
	if _, out := decide(idA, "reject", "segredo"); out["ok"] != false {
		t.Fatalf("reprovar aprovado: %v", out)
	}
	if len(ak.users) != 1 {
		t.Fatalf("conta duplicada: %d", len(ak.users))
	}

	// Pedido de novo com o e-mail aprovado: conflito explicando.
	if rec := signup("maria2"+suffix, emailA, ""); rec.Code != http.StatusConflict || errorCode(t, rec) != "signup.email_approved" {
		t.Fatalf("pedido com e-mail aprovado: %d %s", rec.Code, rec.Body.String())
	}
	// Nome de usuário que já existe no Authentik: recusado na hora (o pedido
	// aprovado com esse nome responde antes da consulta ao Authentik).
	if rec := signup(userA, "novo"+suffix+"@exemplo.com", ""); rec.Code != http.StatusConflict || errorCode(t, rec) != "signup.username_approved" {
		t.Fatalf("usuário existente: %d %s", rec.Code, rec.Body.String())
	}

	// Reprovar: nada no Authentik, mensagem editada.
	userB := "joao" + suffix
	if rec := signup(userB, "joao"+suffix+"@exemplo.com", ""); rec.Code != http.StatusCreated {
		t.Fatalf("cadastro B: %d %s", rec.Code, rec.Body.String())
	}
	_, data = lastSent()
	idB := idFrom(data[1])
	if _, out := decide(idB, "reject", "segredo"); out["ok"] != true {
		t.Fatalf("reprovar: %v", out)
	}
	if len(ak.users) != 1 || !strings.Contains(tg.edited[len(tg.edited)-1]["text"].(string), "Reprovado") {
		t.Fatalf("depois de reprovar: %d usuários, %v", len(ak.users), tg.edited)
	}
	// Reprovado pode pedir de novo.
	if rec := signup(userB, "joao"+suffix+"@exemplo.com", ""); rec.Code != http.StatusCreated {
		t.Fatalf("novo pedido depois de reprovado: %d %s", rec.Code, rec.Body.String())
	}

	// Limite por IP (3 por dia; o honeypot não grava).
	if rec := signup("ze"+suffix, "ze"+suffix+"@exemplo.com", ""); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("limite por IP: %d %s", rec.Code, rec.Body.String())
	}

	// E-mail de senha falhando não desfaz a aprovação, e o aviso aparece.
	_, data = lastSent()
	idC := idFrom(data[0])
	ak.failEmail = true
	if _, out := decide(idC, "approve", "segredo"); out["ok"] != true || !strings.Contains(out["message"].(string), "falhou") {
		t.Fatalf("aprovar com e-mail falhando: %v", out)
	}
	req, err := db.Signups.Get(t.Context(), idC)
	if err != nil || req.Status != store.SignupApproved || req.Failure == nil {
		t.Fatalf("pedido C: %+v %v", req, err)
	}

	// E-mail que já é de outra conta no Authentik (instância compartilhada),
	// sem a pessoa marcar "já tenho conta": quem aprova é avisado desde o
	// envio, e a aprovação põe essa conta no grupo em vez de criar a pedida,
	// sem e-mail de senha (a conta já tem uma).
	ip = "c-" + suffix
	ak.failEmail = false
	ak.users = append(ak.users, authentik.User{PK: 99, Username: "Outro-Projeto" + suffix, Email: "Bia" + suffix + "@Exemplo.com", IsActive: true, Type: "internal",
		Attributes: map[string]any{"settings": map[string]any{"locale": "de", "theme": "dark"}}})
	if rec := signup("bia"+suffix, "bia"+suffix+"@exemplo.com", ""); rec.Code != http.StatusCreated {
		t.Fatalf("cadastro D: %d %s", rec.Code, rec.Body.String())
	}
	text, data = lastSent()
	if !strings.Contains(text, "Outro-Projeto"+suffix) || !strings.Contains(text, "sem criar o usuário pedido") {
		t.Fatalf("mensagem D não avisa da conta existente: %s", text)
	}
	idD := idFrom(data[0])
	usersBefore, recoveryBefore := len(ak.users), len(ak.recovery)
	if _, out := decide(idD, "approve", "segredo"); out["ok"] != true || !strings.Contains(out["message"].(string), "Outro-Projeto") {
		t.Fatalf("aprovar com e-mail de outra conta: %v", out)
	}
	if len(ak.users) != usersBefore || !ak.members[99] || len(ak.recovery) != recoveryBefore {
		t.Fatalf("vincular conta existente: %d usuários, grupo %v, %d e-mails", len(ak.users), ak.members, len(ak.recovery))
	}
	// A conta existente não é alterada: fica com o idioma que já tinha.
	if got := ak.locale(99); got != "de" {
		t.Fatalf("idioma da conta existente mudou: %q", got)
	}
	last := tg.edited[len(tg.edited)-1]
	if last["reply_markup"] != nil || !strings.Contains(last["text"].(string), "Conta existente") {
		t.Fatalf("mensagem de conta vinculada: %v", last)
	}
	if req, _ := db.Signups.Get(t.Context(), idD); req.Status != store.SignupApproved || !req.LinkedExisting || req.AuthentikUsername == nil || *req.AuthentikUsername != "Outro-Projeto"+suffix {
		t.Fatalf("pedido D: %+v", req)
	}

	// Nome de usuário que só difere em maiúsculas de um que existe no
	// Authentik também é recusado.
	if rec := signup("outro-projeto"+suffix, "op"+suffix+"@exemplo.com", ""); rec.Code != http.StatusConflict {
		t.Fatalf("usuário existente com outra caixa: %d %s", rec.Code, rec.Body.String())
	}

	// "Já tenho conta": sem usuário nem apelido; a aprovação só põe no grupo.
	ip = "d-" + suffix
	ak.users = append(ak.users, authentik.User{PK: 98, Username: "caio" + suffix, Email: "caio" + suffix + "@exemplo.com", IsActive: true, Type: "internal"})
	if rec := signupExisting("caio" + suffix + "@exemplo.com"); rec.Code != http.StatusCreated {
		t.Fatalf("pedido de quem tem conta: %d %s", rec.Code, rec.Body.String())
	}
	text, data = lastSent()
	if !strings.Contains(text, "já tem conta") || !strings.Contains(text, "Conta existente: <code>caio"+suffix) || strings.Contains(text, "Usuário:") {
		t.Fatalf("mensagem de quem tem conta: %s", text)
	}
	if _, out := decide(idFrom(data[0]), "approve", "segredo"); out["ok"] != true || !ak.members[98] {
		t.Fatalf("aprovar quem tem conta: %v %v", out, ak.members)
	}
	// Conta existente sem idioma no Authentik continua sem: nada tenta
	// alterá-la (a conta de serviço não tem change_user).
	if got := ak.locale(98); got != "" || ak.patches != 0 {
		t.Fatalf("conta existente alterada: locale %q, %d tentativas", got, ak.patches)
	}

	// Diz ter conta, mas o e-mail não é de nenhuma: avisado no envio, e a
	// aprovação para sem criar nada.
	if rec := signupExisting("ninguem" + suffix + "@exemplo.com"); rec.Code != http.StatusCreated {
		t.Fatalf("pedido sem conta: %d %s", rec.Code, rec.Body.String())
	}
	text, data = lastSent()
	if !strings.Contains(text, "nenhuma conta do Authentik usa este e-mail") {
		t.Fatalf("mensagem sem conta: %s", text)
	}
	usersBefore = len(ak.users)
	idE := idFrom(data[0])
	if _, out := decide(idE, "approve", "segredo"); out["ok"] != false || !strings.Contains(out["message"].(string), "nenhuma conta") || len(ak.users) != usersBefore {
		t.Fatalf("aprovar sem conta: %v", out)
	}
	last = tg.edited[len(tg.edited)-1]
	if last["reply_markup"] == nil || !strings.Contains(last["text"].(string), "Não aprovado") {
		t.Fatalf("mensagem de falha: %v", last)
	}
	if req, _ := db.Signups.Get(t.Context(), idE); req.Status != store.SignupPending {
		t.Fatalf("pedido E deveria voltar a pendente: %s", req.Status)
	}
	if _, out := decide(idE, "reject", "segredo"); out["ok"] != true {
		t.Fatalf("reprovar depois da falha: %v", out)
	}

	// E-mail em duas contas: não dá para escolher, a aprovação para.
	ak.users = append(ak.users,
		authentik.User{PK: 96, Username: "dup1" + suffix, Email: "dup" + suffix + "@exemplo.com", IsActive: true, Type: "internal"},
		authentik.User{PK: 97, Username: "dup2" + suffix, Email: "dup" + suffix + "@exemplo.com", IsActive: true, Type: "internal"})
	if rec := signupExisting("dup" + suffix + "@exemplo.com"); rec.Code != http.StatusCreated {
		t.Fatalf("pedido com e-mail duplicado: %d %s", rec.Code, rec.Body.String())
	}
	_, data = lastSent()
	if _, out := decide(idFrom(data[0]), "approve", "segredo"); out["ok"] != false || !strings.Contains(out["message"].(string), "2 contas") || ak.members[96] || ak.members[97] {
		t.Fatalf("aprovar com e-mail em duas contas: %v", out)
	}

	// Telegram fora do ar: o pedido fica gravado sem mensagem, para o
	// notificador reenviar.
	tg.fail = true
	ip = "b-" + suffix
	if rec := signup("ana"+suffix, "ana"+suffix+"@exemplo.com", ""); rec.Code != http.StatusCreated {
		t.Fatalf("cadastro com telegram fora: %d", rec.Code)
	}
	unsent, err := db.Signups.ListUnsent(t.Context(), time.Now().Add(time.Minute), 100)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, u := range unsent {
		found = found || u.Username == "ana"+suffix
	}
	if !found {
		t.Fatal("pedido sem mensagem não aparece para o notificador")
	}

	// Disponibilidade, para o formulário avisar enquanto a pessoa digita.
	available := func(username string) (bool, string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/signup-requests/username-available?username="+username, nil)
		req.Header.Set("X-Forwarded-For", "e-"+suffix)
		rec := httptest.NewRecorder()
		public.ServeHTTP(rec, req)
		var out struct {
			Available bool   `json:"available"`
			Code      string `json:"code"`
			Message   string `json:"message"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("disponibilidade de %s: %d %s", username, rec.Code, rec.Body.String())
		}
		if out.Available != (out.Code == "") || out.Available != (out.Message == "") {
			t.Errorf("disponibilidade de %s: code e message não batem com available: %s", username, rec.Body.String())
		}
		return out.Available, out.Code
	}
	for username, want := range map[string]string{
		"livre" + suffix:                       "",
		"Livre" + suffix:                       "",
		"ad-min":                               "signup.username_reserved",
		"x":                                    "signup.username_format",
		"outro-projeto" + suffix:               "signup.username_taken",
		"ana" + suffix:                         "signup.username_pending",
		strings.ToUpper(userA[:1]) + userA[1:]: "signup.username_approved",
	} {
		ok, code := available(username)
		if ok != (want == "") || code != want {
			t.Errorf("disponibilidade de %s: %v %q, esperava %q", username, ok, code, want)
		}
	}

	// Modo legacy (o padrão, Mode vazio): nenhum convite foi criado.
	if ak.invitesCreated != 0 {
		t.Fatalf("modo legacy criou %d convites", ak.invitesCreated)
	}
}

// errorCode lê o code de uma resposta de erro no formato de apierr.
func errorCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("erro sem Content-Type JSON (%q): %s", ct, rec.Body.String())
	}
	var out struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Code == "" || out.Message == "" {
		t.Fatalf("erro fora do formato {code, message}: %s", rec.Body.String())
	}
	return out.Code
}

// Sem idioma (pedido antigo, sem language), o e-mail de senha sai em pt-BR.
func TestSendRecoveryEmailDefaultLanguage(t *testing.T) {
	ak := &fakeAuthentik{members: map[int64]bool{}}
	akSrv := httptest.NewServer(ak)
	t.Cleanup(akSrv.Close)
	client := authentik.New(akSrv.URL, "ak-token")
	if err := client.SendRecoveryEmail(t.Context(), 5, "stage-uuid", "days=3", ""); err != nil {
		t.Fatal(err)
	}
	if err := client.SendRecoveryEmail(t.Context(), 5, "stage-uuid", "days=3", "en"); err != nil {
		t.Fatal(err)
	}
	if len(ak.recoveryLang) != 2 || ak.recoveryLang[0] != "pt-BR" || ak.recoveryLang[1] != "en" {
		t.Fatalf("Accept-Language: %v", ak.recoveryLang)
	}
}

// O convite sai no formato do contrato. Não precisa de banco.
func TestCreateInvitationContract(t *testing.T) {
	ak := &fakeAuthentik{members: map[int64]bool{}, inviteFlow: "f1f1f1f1-0000-4000-8000-000000000001"}
	akSrv := httptest.NewServer(ak)
	t.Cleanup(akSrv.Close)
	client := authentik.New(akSrv.URL, "ak-token")

	expires := time.Now().Add(authentik.MaxInvitationValidity).Truncate(time.Second)
	inv, err := client.CreateInvitation(t.Context(), authentik.NewInvitation{
		Name: "ffcom-signup-abc", Flow: ak.inviteFlow, Expires: expires,
		Email: "m@x.com", Username: "maria", DisplayName: "Mari", SignupRequest: "abc", Locale: "en",
	})
	if err != nil || inv.PK == "" || inv.Expires == nil || !inv.Expires.Equal(expires) {
		t.Fatalf("criar convite: %+v %v", inv, err)
	}
	got, _ := ak.invitation("ffcom-signup-abc")
	if !got.guardOK {
		t.Fatalf("guarda negaria: %s", got.guardWhy)
	}
	want := `{"attributes":{"ffcom_signup_request":"abc","settings":{"locale":"en"}},"email":"m@x.com","name":"Mari","username":"maria"}`
	if raw, _ := json.Marshal(got.FixedData); string(raw) != want {
		t.Fatalf("fixed_data:\n got %s\nwant %s", raw, want)
	}
	// Sem idioma, settings fica de fora (o e-mail sai em pt-BR).
	n := authentik.NewInvitation{Email: "m@x.com", Username: "maria", SignupRequest: "abc"}
	if raw, _ := json.Marshal(n.FixedData()); string(raw) != `{"attributes":{"ffcom_signup_request":"abc"},"email":"m@x.com","username":"maria"}` {
		t.Fatalf("fixed_data sem idioma: %s", raw)
	}

	if found, err := client.FindInvitationByName(t.Context(), "ffcom-signup-abc"); err != nil || found == nil || found.PK != inv.PK {
		t.Fatalf("procurar convite: %+v %v", found, err)
	}
	if found, err := client.FindInvitationByName(t.Context(), "ffcom-signup-outro"); err != nil || found != nil {
		t.Fatalf("convite inexistente: %+v %v", found, err)
	}
	// 403 com o convite ainda na lista é falta de permissão de verdade.
	ak.deleteForbidden = true
	deleted, err := client.DeleteInvitation(t.Context(), inv.PK, inv.Name)
	if deleted || !errors.Is(err, authentik.ErrForbidden) {
		t.Fatalf("403 com o convite existindo deveria ser erro: %v %v", deleted, err)
	}
	if strings.Contains(err.Error(), inv.PK) {
		t.Fatal("o token do convite foi para a mensagem de erro")
	}
	ak.deleteForbidden = false
	if deleted, err := client.DeleteInvitation(t.Context(), inv.PK, inv.Name); err != nil || !deleted {
		t.Fatalf("apagar convite: %v %v", deleted, err)
	}
	// Apagar de novo (convite usado ou vencido) não é erro, responda o
	// Authentik 404 ou 403, mas quem
	// chama fica sabendo que ele já não existia.
	if deleted, err := client.DeleteInvitation(t.Context(), inv.PK, inv.Name); err != nil || deleted {
		t.Fatalf("apagar convite que já sumiu (404): %v %v", deleted, err)
	}
	ak.goneForbidden = true
	logged := captureLog(t)
	if deleted, err := client.DeleteInvitation(t.Context(), inv.PK, inv.Name); err != nil || deleted || ak.goneForbiddenHits != 1 {
		t.Fatalf("apagar convite que já sumiu (403): %v %v, %d respostas 403", deleted, err, ak.goneForbiddenHits)
	}
	if out := logged(); !strings.Contains(out, "403 e fora da lista") || strings.Contains(out, inv.PK) || strings.Contains(out, "m@x.com") {
		t.Fatalf("log do 403 fora da lista: %q", out)
	}
	// O convite sumiu, mas outro com o mesmo nome existe (Reenviar): o 403
	// do velho também quer dizer que ele já foi apagado.
	other, err := client.CreateInvitation(t.Context(), authentik.NewInvitation{
		Name: "ffcom-signup-abc", Flow: ak.inviteFlow, Expires: expires, Email: "m@x.com", Username: "maria", SignupRequest: "abc",
	})
	if err != nil {
		t.Fatal(err)
	}
	if deleted, err := client.DeleteInvitation(t.Context(), inv.PK, inv.Name); err != nil || deleted {
		t.Fatalf("apagar convite velho com um novo de mesmo nome: %v %v", deleted, err)
	}
	if found, _ := client.FindInvitationByName(t.Context(), "ffcom-signup-abc"); found == nil || found.PK != other.PK {
		t.Fatalf("o convite novo não deveria ter sido apagado: %+v", found)
	}
	if deleted, err := client.DeleteInvitation(t.Context(), other.PK, other.Name); err != nil || !deleted {
		t.Fatalf("apagar convite novo: %v %v", deleted, err)
	}
	ak.goneForbidden = false
	// Nome sem o prefixo nem chega ao Authentik.
	if _, err := client.CreateInvitation(t.Context(), authentik.NewInvitation{Name: "outro", Flow: ak.inviteFlow, Expires: expires}); err == nil || ak.invitesCreated != 2 {
		t.Fatalf("nome sem prefixo: %v, %d criados", err, ak.invitesCreated)
	}
}

// captureLog desvia o log do processo e devolve uma função que o lê e
// restaura.
func captureLog(t *testing.T) func() string {
	t.Helper()
	var buf bytes.Buffer
	log.SetOutput(&buf)
	restore := func() string {
		log.SetOutput(os.Stderr)
		return buf.String()
	}
	t.Cleanup(func() { restore() })
	return restore
}

// Falha de rede na busca por e-mail não leva o e-mail para o log, mas diz a
// causa.
func TestAuthentikNetworkErrorHidesEmail(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	_, err := authentik.New(srv.URL, "ak-token").FindByEmail(t.Context(), "maria@exemplo.com")
	if err == nil || strings.Contains(err.Error(), "maria") || strings.Contains(err.Error(), "exemplo.com") {
		t.Fatalf("erro de rede da busca: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := authentik.New(srv.URL, "ak-token").FindByEmail(ctx, "maria@exemplo.com"); !errors.Is(err, context.Canceled) {
		t.Fatalf("a causa do erro de rede se perdeu: %v", err)
	}
}

func TestSignupInviteMode(t *testing.T) {
	db := openTestStore(t)

	tg := &fakeTelegram{}
	tgSrv := httptest.NewServer(tg)
	t.Cleanup(tgSrv.Close)
	// DELETE de convite que já sumiu responde 403.
	ak := &fakeAuthentik{members: map[int64]bool{}, inviteFlow: "f1f1f1f1-0000-4000-8000-000000000001", goneForbidden: true}
	akSrv := httptest.NewServer(ak)
	t.Cleanup(akSrv.Close)

	cfg := SignupConfig{
		Telegram:       telegram.New("TOKEN", "-100123", 42).WithBaseURL(tgSrv.URL),
		Authentik:      authentik.New(akSrv.URL, "ak-token"),
		Mode:           SignupModeInvite,
		InviteFlow:     ak.inviteFlow,
		InviteValidity: 7 * 24 * time.Hour,
		UsersGroup:     "ffcom-users",
		DecisionSecret: "segredo",
		MaxPerIPPerDay: 1000,
		MaxPerHour:     1000,
	}
	public := http.NewServeMux()
	public.Handle("POST /api/signup-requests", handleCreateSignup(db, cfg))
	internal := NewInternalHandler(db, IdeasConfig{}, cfg)

	suffix := fmt.Sprintf("%d", time.Now().UnixNano()%1_000_000_000)
	signup := func(name, language string) string {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{
			"fullName": "Maria da Silva", "username": name + suffix, "email": name + suffix + "@exemplo.com",
			"nickname": "Mari", "reason": "Um amigo me chamou para o servidor", "language": language,
		})
		req := httptest.NewRequest(http.MethodPost, "/api/signup-requests", bytes.NewReader(raw))
		req.Header.Set("X-Forwarded-For", "inv-"+suffix)
		rec := httptest.NewRecorder()
		public.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("cadastro %s: %d %s", name, rec.Code, rec.Body.String())
		}
		tg.mu.Lock()
		defer tg.mu.Unlock()
		data := tg.sent[len(tg.sent)-1]["reply_markup"].(map[string]any)["inline_keyboard"].([]any)[0].([]any)[0].(map[string]any)["callback_data"].(string)
		return data[strings.LastIndex(data, ":")+1:]
	}
	decide := func(id, decision string) map[string]any {
		t.Helper()
		raw, _ := json.Marshal(map[string]string{"decision": decision, "by": "@apolonio"})
		req := httptest.NewRequest(http.MethodPost, "/internal/signup-requests/"+id+"/decision", bytes.NewReader(raw))
		req.Header.Set("X-FFCom-Secret", "segredo")
		rec := httptest.NewRecorder()
		internal.ServeHTTP(rec, req)
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("decisão %s: %d %s", decision, rec.Code, rec.Body.String())
		}
		return out
	}
	get := func(id string) store.SignupRequest {
		t.Helper()
		req, err := db.Signups.Get(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		return req
	}
	// lastEdit devolve o texto e o callback_data dos botões da última edição.
	lastEdit := func() (string, []string) {
		t.Helper()
		tg.mu.Lock()
		defer tg.mu.Unlock()
		msg := tg.edited[len(tg.edited)-1]
		var data []string
		if markup, ok := msg["reply_markup"].(map[string]any); ok {
			for _, b := range markup["inline_keyboard"].([]any)[0].([]any) {
				data = append(data, b.(map[string]any)["callback_data"].(string))
			}
		}
		return msg["text"].(string), data
	}
	poller := newSignupService(db, cfg)

	// Aprovar conta nova cria o convite no formato do contrato, sem criar
	// usuário, e a mensagem ganha Reenviar e Cancelar convite.
	idA := signup("ana", "en")
	if out := decide(idA, "approve"); out["ok"] != true || out["message"] != "Convite enviado" {
		t.Fatalf("aprovar no modo convite: %v", out)
	}
	invA, ok := ak.invitation("ffcom-signup-" + idA)
	if !ok || !invA.guardOK || len(ak.users) != 0 {
		t.Fatalf("convite A: %+v (guarda: %s), %d usuários", invA, invA.guardWhy, len(ak.users))
	}
	wantData := fmt.Sprintf(`{"attributes":{"ffcom_signup_request":%q,"settings":{"locale":"en"}},"email":"ana%s@exemplo.com","name":"Mari","username":"ana%s"}`, idA, suffix, suffix)
	if raw, _ := json.Marshal(invA.FixedData); string(raw) != wantData {
		t.Fatalf("fixed_data:\n got %s\nwant %s", raw, wantData)
	}
	if left := time.Until(invA.Expires); left < 7*24*time.Hour-time.Minute || left > 7*24*time.Hour {
		t.Fatalf("validade do convite: %v", left)
	}
	reqA := get(idA)
	if reqA.Status != store.SignupInvited || reqA.InvitationUUID == nil || *reqA.InvitationUUID != invA.PK || reqA.InvitationExpiresAt == nil {
		t.Fatalf("pedido A depois do convite: %+v", reqA)
	}
	text, data := lastEdit()
	if !strings.Contains(text, "Convite enviado para ana"+suffix+"@exemplo.com") || !strings.Contains(text, "vale até") ||
		len(data) != 2 || data[0] != "ffcom-signup:resend:"+idA || data[1] != "ffcom-signup:cancel:"+idA {
		t.Fatalf("mensagem do convite: %s %v", text, data)
	}
	if strings.Contains(text, invA.PK) {
		t.Fatal("o token do convite foi para o Telegram")
	}
	for _, d := range data {
		if len(d) > 64 {
			t.Fatalf("callback_data passa de 64 bytes: %s", d)
		}
	}
	// Pedido novo com o e-mail convidado: conflito explicando.
	raw, _ := json.Marshal(map[string]any{"fullName": "Ana", "username": "ana2" + suffix, "email": "ana" + suffix + "@exemplo.com",
		"nickname": "Ana", "reason": "Um amigo me chamou para o servidor"})
	rec := httptest.NewRecorder()
	public.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/signup-requests", bytes.NewReader(raw)))
	if rec.Code != http.StatusConflict || errorCode(t, rec) != "signup.email_invited" {
		t.Fatalf("pedido com e-mail convidado: %d %s", rec.Code, rec.Body.String())
	}

	// Polling antes de a pessoa aceitar: nada muda.
	poller.pollInvitations(t.Context())
	if get(idA).Status != store.SignupInvited {
		t.Fatal("polling mudou pedido sem conta")
	}
	// A pessoa define a senha: o polling acha a conta pelo atributo e conclui.
	user := ak.accept(t, "ffcom-signup-"+idA)
	poller.pollInvitations(t.Context())
	reqA = get(idA)
	if reqA.Status != store.SignupApproved || reqA.AuthentikUserPK == nil || *reqA.AuthentikUserPK != user.PK || reqA.LinkedExisting {
		t.Fatalf("pedido A depois do aceite: %+v", reqA)
	}
	if text, data := lastEdit(); !strings.Contains(text, "criada pelo convite") || data != nil {
		t.Fatalf("mensagem do aceite: %s %v", text, data)
	}

	// Retentativa (o processo caiu depois de criar o convite e antes de
	// gravar): o convite com o nome do pedido é reaproveitado, sem duplicar.
	idB := signup("bruno", "pt-BR")
	reqB := get(idB)
	if _, err := cfg.Authentik.CreateInvitation(t.Context(), authentik.NewInvitation{
		Name: "ffcom-signup-" + idB, Flow: cfg.InviteFlow, Expires: time.Now().Add(24 * time.Hour),
		Email: reqB.Email, Username: reqB.Username, SignupRequest: idB,
	}); err != nil {
		t.Fatal(err)
	}
	created := ak.invitesCreated
	if out := decide(idB, "approve"); out["ok"] != true {
		t.Fatalf("aprovar B: %v", out)
	}
	invB, _ := ak.invitation("ffcom-signup-" + idB)
	if ak.invitesCreated != created || *get(idB).InvitationUUID != invB.PK {
		t.Fatalf("retentativa duplicou o convite: %d criados (antes %d)", ak.invitesCreated, created)
	}

	// Nome de usuário tomado no meio do caminho: o convite é apagado, o
	// pedido volta a pendente com o motivo e os botões de aprovar/reprovar.
	ak.mu.Lock()
	ak.users = append(ak.users, authentik.User{PK: 500, Username: "bruno" + suffix, Email: "outra@exemplo.com", IsActive: true, Type: "internal"})
	ak.mu.Unlock()
	poller.pollInvitations(t.Context())
	reqB = get(idB)
	if reqB.Status != store.SignupPending || reqB.Failure == nil || !strings.Contains(*reqB.Failure, "tomado") || reqB.InvitationUUID != nil {
		t.Fatalf("pedido B com o nome tomado: %+v", reqB)
	}
	if _, ok := ak.invitation("ffcom-signup-" + idB); ok {
		t.Fatal("convite B não foi apagado")
	}
	if text, data := lastEdit(); !strings.Contains(text, "Não aprovado") || len(data) != 2 || !strings.HasPrefix(data[0], "ffcom-signup:approve:") {
		t.Fatalf("mensagem do nome tomado: %s %v", text, data)
	}
	// Aprovar de novo devolve o mesmo erro de hoje, sem criar convite.
	created = ak.invitesCreated
	if out := decide(idB, "approve"); out["ok"] != false || !strings.Contains(out["message"].(string), "já existe") || ak.invitesCreated != created {
		t.Fatalf("aprovar com nome tomado: %v", out)
	}

	// Expiração: passado o prazo (e a folga), o pedido vence e oferece
	// Reenviar e Reprovar.
	idC := signup("caio", "pt-BR")
	if out := decide(idC, "approve"); out["ok"] != true {
		t.Fatalf("aprovar C: %v", out)
	}
	oldC := *get(idC).InvitationUUID
	// A pessoa abriu o link e não terminou: o convite sumiu, sem conta. O
	// DELETE do convite velho no Reenviar vai dar 403.
	ak.open(t, "ffcom-signup-"+idC)
	poller.now = func() time.Time { return time.Now().Add(8 * 24 * time.Hour) }
	poller.pollInvitations(t.Context())
	poller.now = time.Now
	if get(idC).Status != store.SignupExpired {
		t.Fatalf("pedido C deveria vencer: %s", get(idC).Status)
	}
	if text, data := lastEdit(); !strings.Contains(text, "Convite vencido") || len(data) != 2 || data[0] != "ffcom-signup:resend:"+idC || data[1] != "ffcom-signup:reject:"+idC {
		t.Fatalf("mensagem do vencido: %s %v", text, data)
	}
	// Reenviar: o convite velho sai e entra um novo, mesmo com o 403 do
	// convite velho que já tinha sumido.
	hits := ak.goneForbiddenHits
	if out := decide(idC, "resend"); out["ok"] != true || out["message"] != "Convite reenviado" {
		t.Fatalf("reenviar C: %v", out)
	}
	reqC := get(idC)
	invC, ok := ak.invitation("ffcom-signup-" + idC)
	if reqC.Status != store.SignupInvited || !ok || invC.PK == oldC || *reqC.InvitationUUID != invC.PK {
		t.Fatalf("depois de reenviar: %+v %+v", reqC, invC)
	}
	for _, inv := range ak.invitations {
		if inv.PK == oldC {
			t.Fatal("convite velho de C continua no Authentik")
		}
	}
	if ak.goneForbiddenHits == hits {
		t.Fatal("reenviar não passou pelo 403 do convite que sumiu")
	}
	// Cancelar depois de a pessoa abrir o link (convite sumido, DELETE com
	// 403): o pedido volta a pendente.
	ak.open(t, "ffcom-signup-"+idC)
	hits = ak.goneForbiddenHits
	if out := decide(idC, "cancel"); out["ok"] != true || !strings.Contains(out["message"].(string), "pode já estar aberto") {
		t.Fatalf("cancelar C: %v", out)
	}
	if _, ok := ak.invitation("ffcom-signup-" + idC); ok || get(idC).Status != store.SignupPending || ak.goneForbiddenHits == hits {
		t.Fatalf("depois de cancelar: convite %v, status %s, 403 %d", ok, get(idC).Status, ak.goneForbiddenHits-hits)
	}
	if text, data := lastEdit(); !strings.Contains(text, "Convite cancelado") || !strings.Contains(text, "pode já estar aberto") || len(data) != 2 || !strings.HasPrefix(data[0], "ffcom-signup:approve:") {
		t.Fatalf("mensagem do cancelado: %s %v", text, data)
	}
	// Reenviar e cancelar fora do estado certo só explicam.
	if out := decide(idC, "resend"); out["ok"] != false || !strings.Contains(out["message"].(string), "Pedido pendente") {
		t.Fatalf("reenviar pendente: %v", out)
	}
	if out := decide(idC, "cancel"); out["ok"] != false {
		t.Fatalf("cancelar pendente: %v", out)
	}

	// Reprovar depois de convidado: o convite é apagado antes.
	idD := signup("davi", "")
	if out := decide(idD, "approve"); out["ok"] != true {
		t.Fatalf("aprovar D: %v", out)
	}
	if out := decide(idD, "reject"); out["ok"] != true {
		t.Fatalf("reprovar convidado: %v", out)
	}
	// Reprovar depois de a pessoa abrir o link (convite sumido, DELETE com
	// 403) reprova, mas avisa que o link pode estar aberto em vez de dizer
	// que apagou o convite (ver TestSignupLateAcceptAlert).
	idE := signup("eva", "")
	if out := decide(idE, "approve"); out["ok"] != true {
		t.Fatalf("aprovar E: %v", out)
	}
	ak.open(t, "ffcom-signup-"+idE)
	hits = ak.goneForbiddenHits
	if out := decide(idE, "reject"); out["ok"] != true || get(idE).Status != store.SignupRejected || ak.goneForbiddenHits == hits {
		t.Fatalf("reprovar com o convite sumido: %v, status %s, 403 %d", out, get(idE).Status, ak.goneForbiddenHits-hits)
	} else if !strings.Contains(out["message"].(string), "pode já estar aberto") || get(idE).InvitationWatchUntil == nil {
		t.Fatalf("reprovar com o convite sumido não avisou do link aberto: %v %+v", out, get(idE))
	}
	if text, data := lastEdit(); !strings.Contains(text, "Reprovado") || !strings.Contains(text, "pode já estar aberto") || strings.Contains(text, "Convite apagado") || data != nil {
		t.Fatalf("mensagem do reprovado com o link aberto: %s %v", text, data)
	}
	// Com o convite ainda lá e 403 de verdade, reprovar não finge que
	// apagou: o pedido continua convidado.
	idF := signup("fabi", "")
	if out := decide(idF, "approve"); out["ok"] != true {
		t.Fatalf("aprovar F: %v", out)
	}
	ak.deleteForbidden = true
	if out := decide(idF, "reject"); out["ok"] != false || get(idF).Status != store.SignupInvited {
		t.Fatalf("reprovar com 403 de verdade: %v, status %s", out, get(idF).Status)
	}
	ak.deleteForbidden = false
	if out := decide(idF, "reject"); out["ok"] != true || out["message"] != "Reprovado" {
		t.Fatalf("reprovar F: %v", out)
	}
	if _, ok := ak.invitation("ffcom-signup-" + idD); ok || get(idD).Status != store.SignupRejected {
		t.Fatalf("depois de reprovar: convite %v, status %s", ok, get(idD).Status)
	}
	if text, data := lastEdit(); !strings.Contains(text, "Reprovado") || !strings.Contains(text, "Convite apagado") || data != nil {
		t.Fatalf("mensagem do reprovado: %s %v", text, data)
	}

	// Nenhum usuário foi criado pela API nem houve e-mail de recuperação.
	if len(ak.recovery) != 0 {
		t.Fatalf("modo convite mandou %d e-mails de recuperação", len(ak.recovery))
	}
	for _, u := range ak.users {
		if u.PK < 500 {
			t.Fatalf("usuário criado pela API no modo convite: %+v", u)
		}
	}
}
