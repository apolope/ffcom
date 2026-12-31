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
	akURL  string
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
	h.akURL = akSrv.URL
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

// lastButtons é o teclado da última edição, em JSON.
func (h *inviteHarness) lastButtons() string {
	h.tg.mu.Lock()
	defer h.tg.mu.Unlock()
	raw, _ := json.Marshal(h.tg.edited[len(h.tg.edited)-1]["reply_markup"])
	return string(raw)
}

// stick deixa o pedido preso em approving há mais de 5 minutos.
func (h *inviteHarness) stick(id string) {
	h.t.Helper()
	if _, err := h.sql.Exec(h.t.Context(), `UPDATE signup_requests SET status = 'approving', updated_at = now() - interval '6 minutes' WHERE id = $1`, id); err != nil {
		h.t.Fatal(err)
	}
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

// O pedido pendente que ainda tem um convite vivo também é acompanhado: a
// conta que aparecer gera um aviso, e o pedido continua com quem decide.
func TestSignupPendingWithLiveInvitation(t *testing.T) {
	h := newInviteHarness(t)
	setups := map[string]func(id string){
		// A resposta da criação se perdeu.
		"perdida": func(id string) {
			h.ak.loseCreate = true
			if ok, message := h.decide(id, "approve"); ok {
				t.Fatalf("aprovar com a resposta perdida: %s", message)
			}
		},
		// O reenvio não conseguiu apagar o convite anterior.
		"reenvio": func(id string) {
			h.must(id, "approve")
			h.ak.deleteForbidden = true
			ok, message := h.decide(id, "resend")
			h.ak.deleteForbidden = false
			if ok {
				t.Fatalf("reenviar sem apagar o anterior: %s", message)
			}
		},
	}
	for name, setup := range setups {
		for _, decision := range []string{"approve", "reject"} {
			id := h.signup(name + decision)
			username := name + decision + h.suffix
			setup(id)
			if h.wantStatus(id, store.SignupPending); len(h.live(id)) != 1 {
				t.Fatalf("%s: %d convites", name, len(h.live(id)))
			}
			h.poll(0)
			if got := h.alerts(username); len(got) != 0 {
				t.Fatalf("%s: aviso sem conta: %v", name, got)
			}
			h.ak.accept(t, invitationName(id))
			// Depois do prazo ninguém mais procura.
			h.poll(h.svc.cfg.inviteValidity() + lateAcceptWatch + time.Hour)
			if got := h.alerts(username); len(got) != 0 {
				t.Fatalf("%s: aviso fora do prazo: %v", name, got)
			}
			h.poll(0)
			h.poll(0)
			if got := h.alerts(username); len(got) != 1 || !strings.Contains(got[0], "continuava valendo") {
				t.Fatalf("%s: avisos: %v", name, got)
			}
			h.wantStatus(id, store.SignupPending)

			want := map[string]string{"approve": store.SignupApproved, "reject": store.SignupRejected}[decision]
			h.must(id, decision)
			h.wantStatus(id, want)
			h.poll(0)
			if got := h.alerts(username); len(got) != 1 {
				t.Fatalf("%s: outro aviso depois de %s: %v", name, decision, got)
			}
		}
	}
}

// Depois do aviso de aceite tardio, Reprovar é uma decisão sobre a conta que
// já existe: o pedido fica reprovado, e a conta não é tocada.
func TestSignupRejectAfterLateAlert(t *testing.T) {
	h := newInviteHarness(t)
	id := h.invited("ana")
	inv := h.ak.open(t, invitationName(id))
	h.must(id, "cancel")
	user := h.ak.finish(t, inv)
	h.poll(0)
	if got := h.alerts("ana" + h.suffix); len(got) != 1 {
		t.Fatalf("avisos: %v", got)
	}
	users := len(h.ak.users)
	if message := h.must(id, "reject"); !strings.Contains(message, "não foi alterada") {
		t.Fatalf("reprovar depois do aviso: %s", message)
	}
	req := h.wantStatus(id, store.SignupRejected)
	if req.AuthentikUserPK != nil || len(h.ak.users) != users || !h.ak.members[user.PK] {
		t.Fatalf("reprovar mexeu na conta: %+v", req)
	}
	if text := h.lastEdit(); !strings.Contains(text, "Reprovado") || !strings.Contains(text, "desative-a") {
		t.Fatalf("mensagem: %s", text)
	}
	h.poll(0)
	if got := h.alerts("ana" + h.suffix); len(got) != 1 {
		t.Fatalf("outro aviso depois de reprovar: %v", got)
	}

	// Avisado, a conta foi apagada pela UI e o pedido, aprovado de novo: o
	// aviso velho não vale para o convite novo.
	id = h.invited("bia")
	inv = h.ak.open(t, invitationName(id))
	h.must(id, "cancel")
	h.ak.finish(t, inv)
	h.poll(0)
	h.ak.mu.Lock()
	h.ak.users = h.ak.users[:len(h.ak.users)-1]
	h.ak.mu.Unlock()
	h.must(id, "approve")
	if req := h.wantStatus(id, store.SignupInvited); req.InvitationAlertedAt != nil || req.InvitationWatchUntil != nil {
		t.Fatalf("o convite novo herdou o aviso: %+v", req)
	}
	inv = h.ak.open(t, invitationName(id))
	h.must(id, "cancel")
	h.ak.finish(t, inv)
	h.poll(0)
	if got := h.alerts("bia" + h.suffix); len(got) != 2 {
		t.Fatalf("avisos dos dois convites: %v", got)
	}
}

// O processo caiu no meio de uma decisão: passado o prazo da reserva, o
// notificador devolve o pedido a pendente, sem perder o convite de vista.
func TestSignupReleaseStuck(t *testing.T) {
	h := newInviteHarness(t)
	stick := func(id, age string) {
		t.Helper()
		if _, err := h.sql.Exec(t.Context(), `UPDATE signup_requests SET status = 'approving', updated_at = now() - $2::interval WHERE id = $1`, id, age); err != nil {
			t.Fatal(err)
		}
	}
	release := func() {
		t.Helper()
		stuck, err := h.db.Signups.ListStuck(t.Context(), 1000)
		if err != nil {
			t.Fatal(err)
		}
		for _, req := range stuck {
			if h.ids[req.ID] {
				h.svc.releaseOne(t.Context(), req)
			}
		}
	}

	id := h.signup("ana")
	stick(id, "4 minutes")
	release()
	h.wantStatus(id, store.SignupApproving)
	stick(id, "6 minutes")
	release()
	if req := h.wantStatus(id, store.SignupPending); req.Failure == nil || *req.Failure != store.SignupInterrupted || req.DecidedBy != nil {
		t.Fatalf("pedido solto: %+v", req)
	}
	if text := h.lastEdit(); !strings.Contains(text, "interrompida") || strings.Contains(text, "convite ainda valendo") {
		t.Fatalf("mensagem sem convite: %s", text)
	}
	h.must(id, "approve")
	h.wantStatus(id, store.SignupInvited)

	// Com convite: aprovar de novo o aproveita, e reprovar o apaga.
	for decision, want := range map[string]string{"approve": store.SignupInvited, "reject": store.SignupRejected} {
		id := h.invited("b" + decision)
		uuid := *h.get(id).InvitationUUID
		stick(id, "6 minutes")
		release()
		if req := h.wantStatus(id, store.SignupPending); req.InvitationUUID == nil || !strings.Contains(h.lastEdit(), "convite ainda valendo") {
			t.Fatalf("pedido solto com convite: %+v %s", req, h.lastEdit())
		}
		h.must(id, decision)
		h.wantStatus(id, want)
		live := h.live(id)
		if decision == "approve" && (len(live) != 1 || live[0].PK != uuid) || decision == "reject" && len(live) != 0 {
			t.Fatalf("%s depois de soltar: %+v", decision, live)
		}
	}

	// Alguém retomou a decisão depois de o notificador ler a lista.
	id = h.signup("caio")
	stick(id, "6 minutes")
	read := h.get(id)
	if _, err := h.db.Signups.ClaimApproval(t.Context(), id, "@outra"); err != nil {
		t.Fatal(err)
	}
	h.svc.releaseOne(t.Context(), read)
	h.wantStatus(id, store.SignupApproving)

	// Convite já vencido não é anunciado como valendo.
	id = h.invited("davi")
	if _, err := h.sql.Exec(t.Context(), `UPDATE signup_requests SET invitation_expires_at = now() - interval '1 hour' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	stick(id, "6 minutes")
	release()
	if text := h.lastEdit(); !strings.Contains(text, "interrompida") || strings.Contains(text, "convite ainda valendo") {
		t.Fatalf("mensagem com o convite vencido: %s", text)
	}

	// A edição que mostraria Aprovar e Reprovar falhou, e a mensagem ficou
	// com os botões do convite: clicar neles refaz a mensagem.
	for _, decision := range []string{"resend", "cancel"} {
		id := h.invited("e" + decision)
		stick(id, "6 minutes")
		h.tg.fail = true
		release()
		h.tg.fail = false
		h.wantStatus(id, store.SignupPending)
		if strings.Contains(h.lastEdit(), "interrompida") {
			t.Fatal("a edição devia ter falhado")
		}
		if ok, message := h.decide(id, decision); ok || !strings.Contains(message, "use Aprovar ou Reprovar") {
			t.Fatalf("%s no pedido solto: %v %s", decision, ok, message)
		}
		if text := h.lastEdit(); !strings.Contains(text, "interrompida") {
			t.Fatalf("a mensagem não foi refeita: %s", text)
		}
		if buttons := h.lastButtons(); !strings.Contains(buttons, signupApproveData+id) || !strings.Contains(buttons, signupRejectData+id) || strings.Contains(buttons, signupResendData+id) {
			t.Fatalf("botões da mensagem refeita: %s", buttons)
		}
	}
}

// No modo legacy o notificador também solta o pedido preso, e reprovar avisa
// que a aprovação interrompida pode já ter posto a conta no grupo.
func TestSignupReleaseStuckLegacy(t *testing.T) {
	h := newInviteHarness(t)
	h.svc.cfg.Mode = SignupModeLegacy
	id := h.signup("ana")
	if _, err := h.sql.Exec(t.Context(), `UPDATE signup_requests SET status = 'approving', updated_at = now() - interval '6 minutes' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		RunSignupNotifier(ctx, h.db, h.svc.cfg, 100*time.Millisecond)
	}()
	for deadline := time.Now().Add(10 * time.Second); h.get(id).Status != store.SignupPending && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
	}
	// Deixa a volta em curso editar a mensagem antes de parar.
	time.Sleep(50 * time.Millisecond)
	cancel()
	<-done
	h.wantStatus(id, store.SignupPending)
	if message := h.must(id, "reject"); !strings.Contains(message, "ffcom-users") {
		t.Fatalf("reprovar o pedido solto: %s", message)
	}
	h.wantStatus(id, store.SignupRejected)
	if text := h.lastEdit(); !strings.Contains(text, "Reprovado") || !strings.Contains(text, "ffcom-users; confira") {
		t.Fatalf("mensagem: %s", text)
	}
}

// O envio do aviso falhou enquanto alguém clicava em Aprovar: a reserva do
// aviso é solta mesmo com o status mudado, e a volta seguinte avisa.
func TestSignupAlertReleasedDuringClick(t *testing.T) {
	h := newInviteHarness(t)
	id := h.invited("ana")
	inv := h.ak.open(t, invitationName(id))
	h.must(id, "cancel")
	h.ak.finish(t, inv)
	claimed, err := h.db.Signups.ClaimLateAlert(t.Context(), h.get(id))
	if err != nil {
		t.Fatal(err)
	}
	busy, err := h.db.Signups.ClaimApproval(t.Context(), id, "@outra")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.db.Signups.ReleaseLateAlert(t.Context(), claimed); err != nil {
		t.Fatal(err)
	}
	if err := h.db.Signups.ReleaseApproval(t.Context(), busy, "falhou"); err != nil {
		t.Fatal(err)
	}
	h.poll(0)
	if got := h.alerts("ana" + h.suffix); len(got) != 1 {
		t.Fatalf("avisos: %v", got)
	}
}

// O Authentik respondeu que não criou o convite: não há link nenhum, e
// reprovar não fala em link aberto. O do convite anterior continua contando.
func TestSignupInvitationRefused(t *testing.T) {
	h := newInviteHarness(t)
	for _, status := range []int{http.StatusBadRequest, http.StatusForbidden} {
		id := h.signup(fmt.Sprintf("ana%d", status))
		h.ak.refuseCreate = status
		if ok, message := h.decide(id, "approve"); ok {
			t.Fatalf("aprovar com %d: %s", status, message)
		}
		if req := h.wantStatus(id, store.SignupPending); req.Failure == nil || req.HadInvitation() {
			t.Fatalf("depois do %d: %+v", status, req)
		}
		if message := h.must(id, "reject"); message != "Reprovado" {
			t.Fatalf("reprovar depois do %d: %s", status, message)
		}

		h.ak.refuseCreate = 0
		id = h.invited(fmt.Sprintf("bia%d", status))
		inv := h.ak.open(t, invitationName(id))
		h.ak.refuseCreate = status
		if ok, message := h.decide(id, "resend"); ok {
			t.Fatalf("reenviar com %d: %s", status, message)
		}
		h.ak.refuseCreate = 0
		if message := h.must(id, "reject"); !strings.Contains(message, openLinkText) {
			t.Fatalf("reprovar com o link anterior aberto: %s", message)
		}
		h.ak.finish(t, inv)
		h.poll(0)
		if got := h.alerts(fmt.Sprintf("bia%d", status) + h.suffix); len(got) != 1 {
			t.Fatalf("avisos do link anterior: %v", got)
		}
	}

	// Um 500 não diz se o convite foi criado: a marca fica.
	id := h.signup("caio")
	h.ak.refuseCreate = http.StatusInternalServerError
	if ok, message := h.decide(id, "approve"); ok {
		t.Fatalf("aprovar com 500: %s", message)
	}
	h.ak.refuseCreate = 0
	if req := h.wantStatus(id, store.SignupPending); req.InvitationExpiresAt == nil {
		t.Fatalf("depois do 500: %+v", req)
	}
}

// A dúvida sobre a conta já estar no grupo continua no pedido quando outra
// aprovação falha por outro motivo, até alguém decidir.
func TestSignupAccessDoubt(t *testing.T) {
	h := newInviteHarness(t)
	h.svc.cfg.Mode = SignupModeLegacy
	working := h.svc.cfg.Authentik
	// Com o token errado o Authentik recusa tudo, antes de tocar em conta.
	failApprove := func(id string) {
		t.Helper()
		h.svc.cfg.Authentik = authentik.New(h.akURL, "errado")
		ok, message := h.decide(id, "approve")
		h.svc.cfg.Authentik = working
		if ok {
			t.Fatalf("a aprovação devia ter falhado: %s", message)
		}
		h.wantStatus(id, store.SignupPending)
	}
	wantReject := func(id string, doubt bool) {
		t.Helper()
		message := h.must(id, "reject")
		if strings.Contains(message, store.SignupAccessDoubt) != doubt || strings.Contains(h.lastEdit(), accessWarning) != doubt {
			t.Fatalf("reprovar, dúvida %v: %s / %s", doubt, message, h.lastEdit())
		}
		h.wantStatus(id, store.SignupRejected)
	}

	// Falha sem dúvida nenhuma.
	id := h.signup("ana")
	failApprove(id)
	wantReject(id, false)

	// Solto pelo notificador, e outra aprovação falha duas vezes.
	id = h.signup("bia")
	h.stick(id)
	h.svc.releaseOne(t.Context(), h.get(id))
	failApprove(id)
	failApprove(id)
	if text := h.lastEdit(); strings.Count(text, store.SignupAccessDoubt) != 1 {
		t.Fatalf("a dúvida devia aparecer uma vez: %s", text)
	}
	wantReject(id, true)

	// Retomado por um clique antes de o notificador soltar.
	id = h.signup("caio")
	h.stick(id)
	failApprove(id)
	wantReject(id, true)

	// O Authentik pôs a conta no grupo, e a resposta se perdeu.
	id = h.signup("davi")
	h.ak.loseAddUser = true
	if ok, message := h.decide(id, "approve"); ok {
		t.Fatalf("a resposta perdida devia falhar: %s", message)
	}
	wantReject(id, true)

	// Aprovado depois da dúvida: ela não sobra.
	id = h.signup("eva")
	h.stick(id)
	h.svc.releaseOne(t.Context(), h.get(id))
	h.must(id, "approve")
	if req := h.wantStatus(id, store.SignupApproved); accessDoubtful(req) {
		t.Fatalf("aprovado com dúvida: %s", *req.Failure)
	}

	// No modo convite, reprovar ou cancelar direto o pedido preso.
	h.svc.cfg.Mode = SignupModeInvite
	id = h.signup("fabio")
	h.stick(id)
	wantReject(id, true)
	id = h.invited("gil")
	h.stick(id)
	h.must(id, "cancel")
	wantReject(id, true)
}

// O prazo do clique acaba com a conta já criada: a aprovação é gravada.
func TestSignupLegacyApprovalOutlivesClick(t *testing.T) {
	h := newInviteHarness(t)
	h.svc.cfg.Mode = SignupModeLegacy
	id := h.signup("ana")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	h.ak.during("POST /core/users/1/recovery_email/", cancel)
	if ok, message := h.svc.approve(ctx, id, "@apolonio"); !ok || ctx.Err() == nil {
		t.Fatalf("aprovar com o prazo no fim: %v %s (contexto: %v)", ok, message, ctx.Err())
	}
	h.wantStatus(id, store.SignupApproved)
}

// Uma decisão tomada enquanto a mensagem do pedido pendente é refeita não
// fica escondida pela edição atrasada.
func TestSignupRefreshDuringDecision(t *testing.T) {
	h := newInviteHarness(t)
	id := h.signup("ana")
	h.stick(id)
	h.tg.onEdit = func() { h.must(id, "approve") }
	h.svc.releaseOne(t.Context(), h.get(id))
	h.wantStatus(id, store.SignupInvited)
	if text := h.lastEdit(); !strings.Contains(text, "Convite enviado") || !strings.Contains(h.lastButtons(), signupCancelData+id) {
		t.Fatalf("mensagem atrasada por cima da nova: %s %s", text, h.lastButtons())
	}
}

// Reprovar depois do aviso da conta: o aviso fica como dado mesmo que o
// notificador o solte no meio, e vale também com a conta já apagada.
func TestSignupRejectKeepsAlert(t *testing.T) {
	h := newInviteHarness(t)
	alerted := func(name string) (string, store.SignupRequest) {
		t.Helper()
		id := h.invited(name)
		inv := h.ak.open(t, invitationName(id))
		h.must(id, "cancel")
		h.ak.finish(t, inv)
		claimed, err := h.db.Signups.ClaimLateAlert(t.Context(), h.get(id))
		if err != nil {
			t.Fatal(err)
		}
		return id, claimed
	}

	id, claimed := alerted("ana")
	release := func() {
		if err := h.db.Signups.ReleaseLateAlert(context.Background(), claimed); err != nil {
			t.Error(err)
		}
	}
	h.ak.during("GET /stages/invitation/invitations/", release)
	if message := h.must(id, "reject"); !strings.Contains(message, "não foi alterada") {
		t.Fatalf("reprovar com o aviso solto no meio: %s", message)
	}
	release()
	if req := h.wantStatus(id, store.SignupRejected); req.InvitationAlertedAt == nil {
		t.Fatalf("o aviso se perdeu: %+v", req)
	}

	// Solto com a validade ainda gravada: a conta nasce, o grupo é avisado e
	// ela é apagada pela UI. Não sobra link a acompanhar.
	id = h.invited("bia")
	h.stick(id)
	h.svc.releaseOne(t.Context(), h.get(id))
	h.ak.accept(t, invitationName(id))
	h.poll(0)
	if req := h.wantStatus(id, store.SignupPending); req.InvitationAlertedAt == nil || req.InvitationExpiresAt == nil {
		t.Fatalf("pendente avisado com validade: %+v", req)
	}
	if line := h.svc.pendingLine(h.get(id)); !strings.Contains(line, "já criou a conta") || strings.Contains(line, "ainda valendo") {
		t.Fatalf("mensagem do pendente avisado: %s", line)
	}
	h.ak.mu.Lock()
	h.ak.users = h.ak.users[:len(h.ak.users)-1]
	h.ak.mu.Unlock()
	h.must(id, "reject")
	if req := h.wantStatus(id, store.SignupRejected); req.InvitationAlertedAt == nil || req.InvitationWatchUntil != nil {
		t.Fatalf("reprovar com a conta apagada: %+v", req)
	}
	if text := h.lastEdit(); !strings.Contains(text, "se ainda existir") {
		t.Fatalf("mensagem com a conta apagada: %s", text)
	}
}
