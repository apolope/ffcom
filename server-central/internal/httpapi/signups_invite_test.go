package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"a3sitsolutions.com/ffcom/server-central/internal/authentik"
	"a3sitsolutions.com/ffcom/server-central/internal/store"
	"a3sitsolutions.com/ffcom/server-central/internal/telegram"
)

// inviteHarness é o cadastro ligado a um Telegram e um Authentik falsos, para
// os casos de falha e concorrência do modo convite. Os pedidos dele saem do
// banco no fim, para o notificador de outro teste não os acompanhar.
type inviteHarness struct {
	t      *testing.T
	db     *store.Store
	sql    *pgx.Conn
	tg     *fakeTelegram
	ak     *fakeAuthentik
	svc    *signupService
	suffix string
	ids    map[string]bool
}

func newInviteHarness(t *testing.T) *inviteHarness {
	t.Helper()
	h := &inviteHarness{t: t, db: openTestStore(t), tg: &fakeTelegram{}, ids: map[string]bool{},
		suffix: fmt.Sprintf("%d", time.Now().UnixNano()%1_000_000_000),
		ak:     &fakeAuthentik{members: map[int64]bool{}, inviteFlow: "f1f1f1f1-0000-4000-8000-000000000001", goneForbidden: true}}
	tgSrv := httptest.NewServer(h.tg)
	t.Cleanup(tgSrv.Close)
	akSrv := httptest.NewServer(h.ak)
	t.Cleanup(akSrv.Close)
	h.svc = newSignupService(h.db, SignupConfig{
		Telegram:       telegram.New("TOKEN", "-100123", 42).WithBaseURL(tgSrv.URL),
		Authentik:      authentik.New(akSrv.URL, "ak-token"),
		Mode:           SignupModeInvite,
		InviteFlow:     h.ak.inviteFlow,
		UsersGroup:     "ffcom-users",
		DecisionSecret: "segredo",
	})
	conn, err := pgx.Connect(t.Context(), os.Getenv("FFCOM_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	h.sql = conn
	t.Cleanup(func() {
		ctx := context.Background()
		if _, err := conn.Exec(ctx, `DELETE FROM signup_requests WHERE client_ip = $1`, "h-"+h.suffix); err != nil {
			t.Errorf("limpar pedidos do teste: %v", err)
		}
		conn.Close(ctx)
	})
	return h
}

// signup grava um pedido já com mensagem no Telegram.
func (h *inviteHarness) signup(name string) string {
	h.t.Helper()
	req, err := h.db.Signups.Create(h.t.Context(), store.NewSignup{FullName: "Maria da Silva", Username: name + h.suffix,
		Email: name + h.suffix + "@exemplo.com", Nickname: "Mari", Reason: "Um amigo me chamou", ClientIP: "h-" + h.suffix})
	if err != nil {
		h.t.Fatal(err)
	}
	if err := h.db.Signups.SetTelegramMessage(h.t.Context(), req.ID, 7); err != nil {
		h.t.Fatal(err)
	}
	h.ids[req.ID] = true
	return req.ID
}

// invited grava um pedido e o aprova, deixando-o convidado.
func (h *inviteHarness) invited(name string) string {
	h.t.Helper()
	id := h.signup(name)
	h.must(id, "approve")
	return id
}

func (h *inviteHarness) decide(id, decision string) (bool, string) {
	h.t.Helper()
	raw, _ := json.Marshal(map[string]string{"decision": decision, "by": "@apolonio"})
	req := httptest.NewRequest(http.MethodPost, "/internal/signup-requests/"+id+"/decision", bytes.NewReader(raw))
	req.Header.Set("X-FFCom-Secret", "segredo")
	rec := httptest.NewRecorder()
	NewInternalHandler(h.db, IdeasConfig{}, h.svc.cfg).ServeHTTP(rec, req)
	var out struct {
		OK      bool   `json:"ok"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != http.StatusOK {
		h.t.Errorf("decisão %s: %d %s", decision, rec.Code, rec.Body.String())
	}
	// A resposta pode ir para log e aparece no aviso do clique.
	if strings.Contains(out.Message, "@exemplo.com") || len([]rune(out.Message)) > 200 {
		h.t.Errorf("resposta da decisão %s com e-mail ou longa demais: %s", decision, out.Message)
	}
	return out.OK, out.Message
}

func (h *inviteHarness) must(id, decision string) string {
	h.t.Helper()
	ok, message := h.decide(id, decision)
	if !ok {
		h.t.Fatalf("%s: %s", decision, message)
	}
	return message
}

func (h *inviteHarness) get(id string) store.SignupRequest {
	h.t.Helper()
	req, err := h.db.Signups.Get(h.t.Context(), id)
	if err != nil {
		h.t.Fatal(err)
	}
	return req
}

func (h *inviteHarness) wantStatus(id, want string) store.SignupRequest {
	h.t.Helper()
	req := h.get(id)
	if req.Status != want {
		h.t.Fatalf("status %s, esperava %s: %+v", req.Status, want, req)
	}
	return req
}

// live devolve os convites do pedido que existem no Authentik.
func (h *inviteHarness) live(id string) []fakeInvitation {
	h.ak.mu.Lock()
	defer h.ak.mu.Unlock()
	var out []fakeInvitation
	for _, inv := range h.ak.invitations {
		if inv.Name == invitationName(id) {
			out = append(out, inv)
		}
	}
	return out
}

// poll faz uma volta do notificador só nos pedidos deste teste, como se
// tivessem passado after.
func (h *inviteHarness) poll(after time.Duration) {
	h.t.Helper()
	h.svc.now = func() time.Time { return time.Now().Add(after) }
	defer func() { h.svc.now = time.Now }()
	now := h.svc.now()
	followed, err := h.db.Signups.ListFollowed(h.t.Context(), now, now.Add(-lateAcceptWatch), 1000)
	if err != nil {
		h.t.Fatal(err)
	}
	for _, req := range followed {
		if h.ids[req.ID] {
			h.svc.checkInvitation(h.t.Context(), req)
		}
	}
}

// alerts devolve as mensagens novas do grupo que citam a conta username.
func (h *inviteHarness) alerts(username string) []string {
	h.tg.mu.Lock()
	defer h.tg.mu.Unlock()
	var out []string
	for _, msg := range h.tg.sent {
		if text := msg["text"].(string); strings.Contains(text, "<code>"+username+"</code>") {
			out = append(out, text)
		}
	}
	return out
}

func (h *inviteHarness) lastEdit() string {
	h.tg.mu.Lock()
	defer h.tg.mu.Unlock()
	return h.tg.edited[len(h.tg.edited)-1]["text"].(string)
}

const openLinkText = "pode já estar aberto"

// A criação do convite deu certo, mas a resposta se perdeu: o pedido volta a
// pendente com um convite vivo que ele não conhece.
func TestSignupRejectAfterLostResponse(t *testing.T) {
	h := newInviteHarness(t)
	lost := func(name string) string {
		t.Helper()
		id := h.signup(name)
		h.ak.loseCreate = true
		if ok, message := h.decide(id, "approve"); ok {
			t.Fatalf("aprovação com a resposta perdida: %s", message)
		}
		req := h.wantStatus(id, store.SignupPending)
		if req.InvitationUUID != nil || req.InvitationExpiresAt == nil || len(h.live(id)) != 1 {
			t.Fatalf("depois da resposta perdida: %+v, %d convites", req, len(h.live(id)))
		}
		return id
	}

	// Reprovar apaga o convite vivo, com o servidor no modo convite ou já de
	// volta ao legacy.
	for _, mode := range []string{SignupModeInvite, SignupModeLegacy} {
		id := lost("ana" + mode)
		h.svc.cfg.Mode = mode
		message := h.must(id, "reject")
		h.svc.cfg.Mode = SignupModeInvite
		req := h.wantStatus(id, store.SignupRejected)
		if message != "Reprovado" || len(h.live(id)) != 0 || req.InvitationWatchUntil != nil || !strings.Contains(h.lastEdit(), "Convite apagado") {
			t.Fatalf("modo %s: %q, %d convites, %s", mode, message, len(h.live(id)), h.lastEdit())
		}
	}

	// Aprovar de novo aproveita o convite em vez de mandar outro.
	id := lost("bia")
	h.must(id, "approve")
	if req := h.wantStatus(id, store.SignupInvited); len(h.live(id)) != 1 || *req.InvitationUUID != h.live(id)[0].PK {
		t.Fatalf("aprovar depois da resposta perdida: %+v %+v", req, h.live(id))
	}

	// O link já foi aberto: não há o que apagar, e quem reprova é avisado.
	id = lost("caio")
	inv := h.ak.open(t, invitationName(id))
	if message := h.must(id, "reject"); !strings.Contains(message, openLinkText) {
		t.Fatalf("reprovar com o link aberto: %s", message)
	}
	h.ak.finish(t, inv)
	h.poll(0)
	h.poll(0)
	if got := h.alerts("caio" + h.suffix); len(got) != 1 {
		t.Fatalf("avisos da conta de caio: %v", got)
	}

	// A pessoa já terminou: o pedido é concluído, não reprovado.
	id = lost("davi")
	h.ak.accept(t, invitationName(id))
	if ok, message := h.decide(id, "reject"); ok || !strings.Contains(message, "já criou a conta") {
		t.Fatalf("reprovar com a conta criada: %v %s", ok, message)
	}
	h.wantStatus(id, store.SignupApproved)
	if text := h.lastEdit(); !strings.Contains(text, "criada pelo convite") {
		t.Fatalf("mensagem da conta criada: %s", text)
	}
}

// Reprovar ou cancelar com o link já aberto não impede a pessoa de terminar:
// o grupo é avisado, uma vez só, e nada é alterado.
func TestSignupLateAcceptAlert(t *testing.T) {
	h := newInviteHarness(t)
	for decision, status := range map[string]string{"reject": store.SignupRejected, "cancel": store.SignupPending} {
		id := h.invited(decision)
		username := decision + h.suffix
		inv := h.ak.open(t, invitationName(id))
		if message := h.must(id, decision); !strings.Contains(message, openLinkText) {
			t.Fatalf("%s com o link aberto: %s", decision, message)
		}
		if text := h.lastEdit(); !strings.Contains(text, openLinkText) {
			t.Fatalf("mensagem de %s com o link aberto: %s", decision, text)
		}
		h.poll(0)
		if got := h.alerts(username); len(got) != 0 {
			t.Fatalf("aviso antes de a conta existir: %v", got)
		}
		user := h.ak.finish(t, inv)

		// Fora do prazo ninguém mais procura.
		h.poll(lateAcceptWatch + time.Hour)
		// O Telegram fora do ar não gasta o aviso.
		h.tg.fail = true
		h.poll(0)
		h.tg.fail = false
		if got := h.alerts(username); len(got) != 0 {
			t.Fatalf("aviso inesperado: %v", got)
		}
		users, deleted, requests := len(h.ak.users), h.ak.invitesDeleted, 0
		for range 3 {
			h.poll(time.Minute)
			if requests == 0 {
				requests = h.ak.requests
			}
		}
		if got := h.alerts(username); len(got) != 1 || strings.Contains(got[0], "@exemplo.com") {
			t.Fatalf("avisos depois de %s: %v", decision, got)
		}
		if h.ak.requests != requests {
			t.Fatalf("pedido já avisado continua sendo consultado: %d chamadas a mais", h.ak.requests-requests)
		}
		req := h.wantStatus(id, status)
		if req.AuthentikUserPK != nil || len(h.ak.users) != users || h.ak.patches != 0 || h.ak.invitesDeleted != deleted || !h.ak.members[user.PK] {
			t.Fatalf("o aviso alterou algo: %+v", req)
		}
	}

	// O link velho continua contando depois de um Reenviar: o convite novo é
	// apagado de verdade, o velho não.
	id := h.invited("velho")
	old := h.ak.open(t, invitationName(id))
	h.must(id, "resend")
	if message := h.must(id, "reject"); !strings.Contains(message, openLinkText) || len(h.live(id)) != 0 {
		t.Fatalf("reprovar depois de reenviar: %s, %d convites", message, len(h.live(id)))
	}
	h.ak.finish(t, old)
	h.poll(0)
	if got := h.alerts("velho" + h.suffix); len(got) != 1 {
		t.Fatalf("aviso do link velho: %v", got)
	}
	// Convite apagado antes de alguém abrir não gera aviso nem consulta.
	id = h.invited("limpo")
	if message := h.must(id, "cancel"); message != "Convite cancelado" {
		t.Fatalf("cancelar com o link fechado: %s", message)
	}
	if message := h.must(id, "reject"); message != "Reprovado" || h.get(id).InvitationWatchUntil != nil {
		t.Fatalf("reprovar depois de cancelar: %s", message)
	}
}

// Dois cliques ao mesmo tempo, ou um clique e o notificador: o pedido nunca
// termina pendente ou reprovado com um convite vivo, nem convidado sem ele.
func TestSignupInviteRaces(t *testing.T) {
	h := newInviteHarness(t)

	// Reenviar no meio do Cancelar e do Reprovar.
	for decision, status := range map[string]string{"cancel": store.SignupPending, "reject": store.SignupRejected} {
		id := h.invited("a" + decision)
		ran := false
		h.ak.during("DELETE /stages/invitation/", func() {
			ran = true
			if ok, message := h.decide(id, "resend"); ok || !strings.Contains(message, "em andamento") {
				t.Errorf("reenviar no meio de %s: %v %s", decision, ok, message)
			}
		})
		h.must(id, decision)
		h.wantStatus(id, status)
		if !ran || len(h.live(id)) != 0 {
			t.Fatalf("%s com reenvio no meio (rodou: %v) deixou %d convites", decision, ran, len(h.live(id)))
		}
	}

	// Cancelar, Reprovar e o notificador no meio do Reenviar, com o convite
	// novo prestes a ser criado.
	for name, interfere := range map[string]func(id string){
		"cancel": func(id string) {
			if ok, message := h.decide(id, "cancel"); ok || !strings.Contains(message, "em andamento") {
				t.Errorf("cancelar no meio do reenvio: %v %s", ok, message)
			}
		},
		"reject": func(id string) {
			if ok, message := h.decide(id, "reject"); ok || !strings.Contains(message, "em andamento") {
				t.Errorf("reprovar no meio do reenvio: %v %s", ok, message)
			}
		},
	} {
		id := h.invited("b" + name)
		ran := false
		h.ak.during("POST /stages/invitation/", func() { ran = true; interfere(id) })
		h.must(id, "resend")
		req := h.wantStatus(id, store.SignupInvited)
		if live := h.live(id); !ran || len(live) != 1 || live[0].PK != *req.InvitationUUID {
			t.Fatalf("%s no meio do reenvio (rodou: %v): %+v %+v", name, ran, req, live)
		}
	}

	// O notificador leu o pedido antes do Reenviar e age depois (ou no meio):
	// o vencimento e o nome tomado valem para o convite velho, não para o novo.
	for _, when := range []string{"depois", "no meio"} {
		for _, reason := range []string{"vencido", "tomado"} {
			id := h.invited("c")
			read := h.get(id)
			stale := func() {
				late := *h.svc
				late.now = func() time.Time { return read.InvitationExpiresAt.Add(time.Hour) }
				if reason == "tomado" {
					h.ak.mu.Lock()
					h.ak.users = append(h.ak.users, authentik.User{PK: 600, Username: read.Username, Email: "outra@x.com", IsActive: true})
					h.ak.mu.Unlock()
					defer func() {
						h.ak.mu.Lock()
						h.ak.users = h.ak.users[:len(h.ak.users)-1]
						h.ak.mu.Unlock()
					}()
				}
				late.checkInvitation(t.Context(), read)
			}
			if when == "no meio" {
				h.ak.during("POST /stages/invitation/", stale)
			}
			h.must(id, "resend")
			if when == "depois" {
				stale()
			}
			req := h.wantStatus(id, store.SignupInvited)
			if live := h.live(id); len(live) != 1 || live[0].PK != *req.InvitationUUID || *req.InvitationUUID == *read.InvitationUUID {
				t.Fatalf("notificador %s do reenvio (%s): %+v %+v", when, reason, req, live)
			}
			h.must(id, "reject")
		}
	}

	// O notificador acha a conta no meio do Reprovar: quem reservou decide, e
	// a volta seguinte avisa.
	id := h.invited("d")
	read := h.get(id)
	inv := h.ak.open(t, invitationName(id))
	h.ak.during("DELETE /stages/invitation/", func() {
		h.ak.finish(t, inv)
		h.svc.checkInvitation(t.Context(), read)
	})
	h.must(id, "reject")
	h.wantStatus(id, store.SignupRejected)
	h.poll(0)
	if got := h.alerts("d" + h.suffix); len(got) != 1 {
		t.Fatalf("aviso da conta criada no meio do Reprovar: %v", got)
	}
}

// Quem abriu o link perto do fim e terminou depois de o pedido vencer também
// tem o pedido concluído, enquanto ele é acompanhado.
func TestSignupAcceptAfterExpired(t *testing.T) {
	h := newInviteHarness(t)
	id := h.invited("ana")
	inv := h.ak.open(t, invitationName(id))
	validity := h.svc.cfg.inviteValidity()
	h.poll(validity + time.Hour)
	h.wantStatus(id, store.SignupExpired)
	user := h.ak.finish(t, inv)

	// Passado o prazo, ninguém mais procura.
	h.poll(validity + lateAcceptWatch + time.Hour)
	h.wantStatus(id, store.SignupExpired)

	h.poll(validity + 2*time.Hour)
	if req := h.wantStatus(id, store.SignupApproved); req.AuthentikUserPK == nil || *req.AuthentikUserPK != user.PK {
		t.Fatalf("pedido vencido e aceito: %+v", req)
	}
	if text := h.lastEdit(); !strings.Contains(text, "criada pelo convite") {
		t.Fatalf("mensagem: %s", text)
	}
}

// O convite foi criado, mas o pedido não pôde ser marcado como convidado: ele
// volta a pendente na hora, sem ficar preso em approving.
func TestSignupMarkInvitedFailure(t *testing.T) {
	h := newInviteHarness(t)
	exec := func(sql string) {
		t.Helper()
		if _, err := h.sql.Exec(context.Background(), sql); err != nil {
			t.Fatal(err)
		}
	}
	id := h.signup("ana")
	exec(`CREATE FUNCTION test_fail_invited() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'falha do teste'; END $$`)
	drop := func() { exec(`DROP FUNCTION IF EXISTS test_fail_invited() CASCADE`) }
	t.Cleanup(drop)
	exec(`CREATE TRIGGER test_fail_invited BEFORE UPDATE ON signup_requests FOR EACH ROW
		WHEN (NEW.status = 'invited' AND NEW.id = '` + id + `') EXECUTE FUNCTION test_fail_invited()`)
	if ok, message := h.decide(id, "approve"); ok || !strings.Contains(message, "aprove de novo") {
		t.Fatalf("aprovar com o banco falhando: %v %s", ok, message)
	}
	if req := h.wantStatus(id, store.SignupPending); req.Failure == nil || len(h.live(id)) != 1 {
		t.Fatalf("depois da falha: %+v, %d convites", req, len(h.live(id)))
	}
	drop()
	h.must(id, "approve")
	if h.wantStatus(id, store.SignupInvited); h.ak.invitesCreated != 1 {
		t.Fatalf("aprovar de novo criou outro convite: %d", h.ak.invitesCreated)
	}

	// O prazo do clique acaba com o convite sendo criado: a reserva é solta
	// mesmo assim, e reprovar acha o convite.
	id = h.signup("bia")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	h.ak.during("POST /stages/invitation/", cancel)
	if ok, message := h.svc.approve(ctx, id, "@apolonio"); ok {
		t.Fatalf("aprovar com o prazo vencido: %s", message)
	}
	h.wantStatus(id, store.SignupPending)
	for deadline := time.Now().Add(5 * time.Second); len(h.live(id)) == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("o Authentik falso não criou o convite")
		}
	}
	h.must(id, "reject")
	if h.wantStatus(id, store.SignupRejected); len(h.live(id)) != 0 {
		t.Fatal("reprovar deixou o convite vivo")
	}
}

// No modo legacy, reprovar e acompanhar não falam com o Authentik quando o
// pedido nunca passou pelo modo convite.
func TestSignupLegacyRejectMakesNoCalls(t *testing.T) {
	h := newInviteHarness(t)
	h.svc.cfg.Mode = SignupModeLegacy
	id := h.signup("ana")
	h.poll(0)
	if message := h.must(id, "reject"); message != "Reprovado" {
		t.Fatalf("reprovar em legacy: %s", message)
	}
	h.poll(0)
	h.wantStatus(id, store.SignupRejected)
	if text := h.lastEdit(); h.ak.requests != 0 || strings.Contains(text, "onvite") {
		t.Fatalf("legacy fez %d chamadas ao Authentik; mensagem: %s", h.ak.requests, text)
	}
	if ok, message := h.decide(id, "reject"); ok || message != "Pedido já reprovado por @apolonio" || h.ak.requests != 0 {
		t.Fatalf("reprovar de novo: %v %s", ok, message)
	}
}
