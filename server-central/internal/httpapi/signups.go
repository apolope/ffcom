package httpapi

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/mail"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"a3sitsolutions.com/ffcom/server-central/internal/apierr"
	"a3sitsolutions.com/ffcom/server-central/internal/authentik"
	"a3sitsolutions.com/ffcom/server-central/internal/store"
	"a3sitsolutions.com/ffcom/server-central/internal/telegram"
)

// Pedidos de cadastro feitos pela home page. A pessoa preenche o
// formulário (rota pública, sem login, porque ela ainda não tem conta), o
// pedido vai para o tópico do FFCom no grupo "Rede" do Telegram com botões
// de aprovar e reprovar, e o clique volta pelo a3s-network-monitor (dono do
// webhook do bot) até o listener interno. Aprovado, o usuário é criado no
// Authentik, entra no grupo ffcom-users e recebe o e-mail de definir senha.
// Reprovado, nada é enviado à pessoa. Quem já tem conta no Authentik (a
// instância é compartilhada com outros projetos) marca isso no formulário
// e não informa nome de usuário nem apelido: a aprovação acha a conta pelo
// e-mail e só a põe no grupo. Ver docs/architecture.md, "Decisão:
// cadastro com aprovação pelo Telegram".
//
// No modo convite (SIGNUP_MODE=invite) a aprovação de conta nova não cria o
// usuário: cria um convite no Authentik, cujo
// e-mail sai do próprio Authentik. A pessoa define a senha pelo link e o
// flow cria a conta já em ffcom-users; o notificador acompanha o convite e
// conclui o pedido quando a conta aparece.

// Modos de cadastro (SIGNUP_MODE).
const (
	// SignupModeLegacy cria o usuário pela API e manda o e-mail de
	// recuperação para a pessoa definir a senha.
	SignupModeLegacy = "legacy"
	// SignupModeInvite cria um convite no Authentik; quem cria o usuário é
	// o flow do convite.
	SignupModeInvite = "invite"
)

// invitationExpiryGrace é quanto o notificador espera, depois da validade
// do convite, antes de marcá-lo vencido. O Authentik apaga o convite de uso
// único quando a pessoa abre o link, e a conta só nasce quando ela manda a
// senha; quem abriu pouco antes de vencer ainda pode estar no meio do flow.
const invitationExpiryGrace = 30 * time.Minute

// lateAcceptWatch é por quanto tempo, depois de o link ter sido aberto (ou,
// sem saber quando, depois da decisão ou da validade), o notificador ainda
// procura a conta de um pedido vencido, cancelado ou reprovado. O flow aberto
// vive na sessão do navegador da pessoa, que o FFCom não enxerga.
const lateAcceptWatch = 7 * 24 * time.Hour

// openLinkWarning é o aviso a quem reprova ou cancela um pedido cujo convite
// já tinha sumido do Authentik.
const openLinkWarning = "o link do convite pode já estar aberto, e a conta ainda pode ser criada; se for, aviso no grupo"

// detached devolve um contexto curto que não vence com o do clique, para
// gravar e mostrar o que já aconteceu no Authentik (ou soltar a reserva do
// pedido) mesmo que o prazo do clique tenha acabado.
func detached(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
}

// SignupConfig liga os pedidos de cadastro. Sem Telegram ou Authentik a
// rota pública responde 503.
type SignupConfig struct {
	Telegram  *telegram.Client
	Authentik *authentik.Client
	// Mode é SignupModeLegacy (vazio vale legacy) ou SignupModeInvite.
	Mode string
	// InviteFlow é o pk (uuid) do flow do convite, usado no modo convite.
	InviteFlow string
	// InviteValidity é a validade do convite (até
	// authentik.MaxInvitationValidity; zero vale o máximo).
	InviteValidity time.Duration
	// UsersGroup é o grupo que dá acesso ao FFCom (ffcom-users).
	UsersGroup string
	// RecoveryEmailStage é o uuid do stage de e-mail do fluxo de
	// recuperação do Authentik, usado para mandar o link de definir senha.
	RecoveryEmailStage string
	// RecoveryTokenDuration é a validade do link (formato do Authentik,
	// ex. "days=3").
	RecoveryTokenDuration string
	// DecisionSecret é conferido no header X-FFCom-Secret das decisões que
	// o monitor repassa.
	DecisionSecret string
	// MaxPerIPPerDay e MaxPerHour seguram flood no formulário público, que
	// não tem login: por IP em 24 h e no total por hora (o grupo aceita ~20
	// mensagens por minuto e é dividido com o monitor).
	MaxPerIPPerDay int
	MaxPerHour     int
}

func (c SignupConfig) enabled() bool {
	return c.Telegram != nil && c.Authentik != nil
}

func (c SignupConfig) inviteMode() bool {
	return c.Mode == SignupModeInvite
}

func (c SignupConfig) inviteValidity() time.Duration {
	if c.InviteValidity <= 0 || c.InviteValidity > authentik.MaxInvitationValidity {
		return authentik.MaxInvitationValidity
	}
	return c.InviteValidity
}

// Prefixos do callback_data dos botões. O monitor despacha por prefixo e
// repassa ao FFCom tudo que começa com signupCallbackPrefix; o trecho do
// meio vira o campo decision da rota interna. resend e cancel só aparecem
// no modo convite.
const (
	signupCallbackPrefix = "ffcom-signup:"
	signupApproveData    = signupCallbackPrefix + "approve:"
	signupRejectData     = signupCallbackPrefix + "reject:"
	signupResendData     = signupCallbackPrefix + "resend:"
	signupCancelData     = signupCallbackPrefix + "cancel:"
)

var (
	signupUsernamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{2,29}$`)
	uuidPattern           = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

// reservedUsernames são nomes que ninguém pede pelo formulário, por
// parecerem da equipe, do sistema ou de outro serviço da infra. A
// comparação ignora ponto, hífen e sublinhado ("ad.min" também cai). O
// site/cadastro.js tem uma cópia só para avisar antes do envio; vale a
// daqui.
var reservedUsernames = map[string]bool{
	"a3s": true, "a3sitsolutions": true, "abuse": true, "admin": true, "administrador": true,
	"administrator": true, "ajuda": true, "akadmin": true, "api": true, "authentik": true,
	"bot": true, "contato": true, "dono": true, "equipe": true, "ffcom": true, "help": true,
	"info": true, "mod": true, "moderacao": true, "moderador": true, "moderator": true,
	"noreply": true, "null": true, "oficial": true, "official": true, "owner": true,
	"postmaster": true, "root": true, "security": true, "seguranca": true, "sistema": true,
	"staff": true, "suporte": true, "support": true, "system": true, "telegram": true,
	"undefined": true, "webmaster": true, "www": true,
}

// usernameProblem devolve por que username (já em minúsculas) não pode ser
// pedido, ou nil se o formato é aceito. Não confere se está em uso.
func usernameProblem(username string) *apierr.Problem {
	if !signupUsernamePattern.MatchString(username) {
		return apierr.NewParams("signup.username_format", "o nome de usuário precisa ter de 3 a 30 caracteres: letras minúsculas sem acento, números, ponto, hífen ou sublinhado, começando por letra ou número", apierr.Params{"min": 3, "max": 30})
	}
	bare := strings.NewReplacer(".", "", "-", "", "_", "").Replace(username)
	if reservedUsernames[bare] {
		return apierr.New("signup.username_reserved", "esse nome de usuário é reservado; escolha outro")
	}
	return nil
}

// cleanLine tira espaços das pontas, junta espaços repetidos e recusa
// caracteres de controle (quebra de linha inclusive), devolvendo o texto e
// se ele tem entre min e max caracteres.
func cleanLine(raw string, min, max int) (string, bool) {
	for _, r := range raw {
		if unicode.IsControl(r) {
			return "", false
		}
	}
	text := strings.Join(strings.Fields(raw), " ")
	n := utf8.RuneCountInString(text)
	return text, n >= min && n <= max
}

// cleanText é cleanLine para texto de várias linhas (o motivo): aceita
// quebras de linha, limitadas a linhas não vazias.
func cleanText(raw string, min, max int) (string, bool) {
	var lines []string
	for _, line := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		clean, _ := cleanLine(line, 0, max)
		if clean == "" {
			if strings.TrimSpace(line) != "" {
				return "", false
			}
			continue
		}
		lines = append(lines, clean)
	}
	text := strings.Join(lines, "\n")
	n := utf8.RuneCountInString(text)
	return text, n >= min && n <= max
}

// validEmail normaliza e confere o e-mail: um endereço só, sem nome, com
// domínio que tenha ponto.
func validEmail(raw string) (string, bool) {
	email := strings.ToLower(strings.TrimSpace(raw))
	if len(email) < 3 || len(email) > 254 {
		return "", false
	}
	addr, err := mail.ParseAddress(email)
	if err != nil || addr.Address != email || addr.Name != "" {
		return "", false
	}
	at := strings.LastIndex(email, "@")
	domain := email[at+1:]
	if !strings.Contains(domain, ".") || strings.HasPrefix(domain, ".") || strings.HasSuffix(domain, ".") {
		return "", false
	}
	return email, true
}

type signupBody struct {
	FullName string `json:"fullName"`
	Username string `json:"username"`
	Email    string `json:"email"`
	Nickname string `json:"nickname"`
	Reason   string `json:"reason"`
	// ExistingAccount é a caixa "já tenho conta": nome de usuário e apelido
	// são ignorados, porque a conta já tem os dela.
	ExistingAccount bool `json:"existingAccount"`
	// Website é um campo escondido no formulário: gente não vê e não
	// preenche, robô de formulário preenche.
	Website string `json:"website"`
	// Language é o idioma do site no envio (site/cadastro.js). Opcional:
	// valor ausente ou não suportado só deixa o pedido sem idioma, e o
	// Authentik segue o do navegador.
	Language string `json:"language"`
}

// validate devolve o pedido normalizado ou a mensagem do primeiro campo
// inválido.
func (b signupBody) validate() (store.NewSignup, *apierr.Problem) {
	var n store.NewSignup
	var ok bool
	if n.FullName, ok = cleanLine(b.FullName, 2, 80); !ok {
		return n, apierr.NewParams("signup.full_name_length", "o nome precisa ter entre 2 e 80 caracteres", apierr.Params{"min": 2, "max": 80})
	}
	n.ExistingAccount = b.ExistingAccount
	if !n.ExistingAccount {
		n.Username = strings.ToLower(strings.TrimSpace(b.Username))
		if problem := usernameProblem(n.Username); problem != nil {
			return n, problem
		}
	}
	if n.Email, ok = validEmail(b.Email); !ok {
		return n, apierr.New("signup.email_invalid", "e-mail inválido")
	}
	if !n.ExistingAccount {
		if n.Nickname, ok = cleanLine(b.Nickname, 2, 32); !ok {
			return n, apierr.NewParams("signup.nickname_length", "o apelido precisa ter entre 2 e 32 caracteres", apierr.Params{"min": 2, "max": 32})
		}
	}
	if n.Reason, ok = cleanText(b.Reason, 10, 500); !ok {
		return n, apierr.NewParams("signup.reason_length", "conte em 10 a 500 caracteres por que quer entrar no FFCom", apierr.Params{"min": 10, "max": 500})
	}
	if store.ValidLanguage(b.Language) {
		language := b.Language
		n.Language = &language
	}
	return n, nil
}

type signupService struct {
	cfg     SignupConfig
	signups *store.SignupStore
	now     func() time.Time
}

func newSignupService(db *store.Store, cfg SignupConfig) *signupService {
	return &signupService{cfg: cfg, signups: db.Signups, now: time.Now}
}

// POST /api/signup-requests — público. Grava o pedido e manda ao Telegram.
func handleCreateSignup(db *store.Store, cfg SignupConfig) http.Handler {
	s := newSignupService(db, cfg)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !cfg.enabled() {
			apierr.Write(w, http.StatusServiceUnavailable, "signup.unavailable", "cadastro indisponível no momento")
			return
		}
		var body signupBody
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body); err != nil {
			apierr.Write(w, http.StatusBadRequest, "common.invalid_body", "corpo da requisição inválido")
			return
		}
		if body.Website != "" {
			// Robô: responde como se tivesse dado certo, sem gravar nada.
			writeJSON(w, http.StatusCreated, map[string]string{"status": store.SignupPending})
			return
		}
		n, problem := body.validate()
		if problem != nil {
			apierr.WriteProblem(w, http.StatusBadRequest, problem)
			return
		}
		n.ClientIP = clientIP(r)

		ctx := r.Context()
		now := s.now()
		if count, err := s.signups.CountSince(ctx, n.ClientIP, now.Add(-24*time.Hour)); err != nil {
			log.Printf("cadastro: %v", err)
		} else if count >= cfg.MaxPerIPPerDay {
			apierr.Write(w, http.StatusTooManyRequests, "signup.ip_daily_limit", "muitos pedidos saíram desta rede hoje; tente de novo amanhã")
			return
		}
		if count, err := s.signups.CountSince(ctx, "", now.Add(-time.Hour)); err != nil {
			log.Printf("cadastro: %v", err)
		} else if count >= cfg.MaxPerHour {
			apierr.Write(w, http.StatusTooManyRequests, "signup.hourly_limit", "muitos pedidos agora; tente de novo daqui a uma hora")
			return
		}

		if existing, err := s.signups.OpenOrApprovedFor(ctx, n.Email, n.Username); err == nil {
			apierr.WriteProblem(w, http.StatusConflict, conflictProblem(existing, n))
			return
		} else if !errors.Is(err, store.ErrNotFound) {
			log.Printf("cadastro: %v", err)
			apierr.Write(w, http.StatusInternalServerError, "signup.previous_check_failed", "erro ao conferir pedidos anteriores")
			return
		}
		// O nome de usuário é público nos apps da instância, então conferir
		// aqui não expõe nada e poupa a pessoa de esperar uma aprovação que
		// falharia. Authentik fora do ar não bloqueia o pedido: a aprovação
		// confere de novo.
		if !n.ExistingAccount {
			if u, err := cfg.Authentik.FindUsername(ctx, n.Username); err != nil {
				log.Printf("cadastro: conferir usuário no authentik: %v", err)
			} else if u != nil {
				apierr.Write(w, http.StatusConflict, "signup.username_taken", "esse nome de usuário já está em uso; escolha outro")
				return
			}
		}
		// O e-mail também é conferido, mas o resultado só vai para a
		// mensagem de quem aprova: a resposta é a mesma havendo conta ou
		// não, para o formulário não servir de consulta de quem tem conta.
		n.EmailAccounts = s.emailAccounts(ctx, n.Email)

		req, err := s.signups.Create(ctx, n)
		if errors.Is(err, store.ErrConflict) {
			apierr.Write(w, http.StatusConflict, "signup.request_pending", "já existe um pedido em análise com este e-mail ou nome de usuário")
			return
		}
		if err != nil {
			log.Printf("cadastro: %v", err)
			apierr.Write(w, http.StatusInternalServerError, "signup.save_failed", "erro ao gravar o pedido")
			return
		}
		// Falha no Telegram não perde o pedido: o notificador tenta de novo.
		s.notify(ctx, req)
		writeJSON(w, http.StatusCreated, map[string]string{"status": store.SignupPending})
	})
}

// emailAccounts lista, para a mensagem do Telegram, as contas do Authentik
// com o e-mail email ("" se nenhuma, nil se não deu para conferir).
func (s *signupService) emailAccounts(ctx context.Context, email string) *string {
	users, err := s.cfg.Authentik.FindByEmail(ctx, email)
	if err != nil {
		log.Printf("cadastro: conferir e-mail no authentik: %v", err)
		return nil
	}
	names := make([]string, 0, len(users))
	for _, u := range users {
		names = append(names, u.Username)
	}
	joined := strings.Join(names, ", ")
	return &joined
}

// handleUsernameAvailable responde se um nome de usuário pode ser pedido,
// para o formulário avisar enquanto a pessoa digita:
//
//	GET /api/signup-requests/username-available?username=maria
//	{"available": false, "code": "signup.username_taken", "message": "esse nome de usuário já está em uso; escolha outro"}
//
// code, message e params (quando houver) seguem o formato dos erros da API
// (docs/protocol.md, "Erros da API HTTP"), para o front traduzir o motivo.
//
// Público como o envio, e não revela nada que o envio não revele (o nome
// de usuário é público nos apps da instância). Além do limite geral por
// IP, tem um próprio, para a rota não virar varredura de nomes. O envio
// confere tudo de novo, então esta rota é só conforto.
func handleUsernameAvailable(db *store.Store, cfg SignupConfig) http.Handler {
	s := newSignupService(db, cfg)
	limiter := newRateLimiter(30, 10)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !cfg.enabled() {
			apierr.Write(w, http.StatusServiceUnavailable, "signup.unavailable", "cadastro indisponível no momento")
			return
		}
		if !limiter.allow(clientIP(r)) {
			w.Header().Set("Retry-After", "5")
			apierr.Write(w, http.StatusTooManyRequests, "signup.too_many_checks", "muitas consultas; espere um pouco")
			return
		}
		username := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("username")))
		answer := func(problem *apierr.Problem) {
			out := map[string]any{"available": problem == nil, "message": ""}
			if problem != nil {
				out["code"] = problem.Code
				out["message"] = problem.Message
				if problem.Params != nil {
					out["params"] = problem.Params
				}
			}
			writeJSON(w, http.StatusOK, out)
		}
		if problem := usernameProblem(username); problem != nil {
			answer(problem)
			return
		}
		ctx := r.Context()
		if existing, err := s.signups.OpenOrApprovedFor(ctx, "", username); err == nil {
			answer(conflictProblem(existing, store.NewSignup{Username: username}))
			return
		} else if !errors.Is(err, store.ErrNotFound) {
			log.Printf("cadastro: %v", err)
			apierr.Write(w, http.StatusInternalServerError, "signup.username_check_failed", "erro ao conferir o nome")
			return
		}
		u, err := cfg.Authentik.FindUsername(ctx, username)
		if err != nil {
			log.Printf("cadastro: conferir usuário no authentik: %v", err)
			apierr.Write(w, http.StatusServiceUnavailable, "signup.check_unavailable", "não deu para conferir agora")
			return
		}
		if u != nil {
			answer(apierr.New("signup.username_taken", "esse nome de usuário já está em uso; escolha outro"))
			return
		}
		answer(nil)
	})
}

// conflictProblem explica por que um pedido novo esbarra em existing.
func conflictProblem(existing store.SignupRequest, n store.NewSignup) *apierr.Problem {
	byEmail := existing.Email == n.Email
	switch {
	case existing.Status == store.SignupApproved && byEmail:
		return apierr.New("signup.email_approved", "já existe uma conta aprovada com este e-mail; confira o e-mail de definir senha ou entre no app")
	case existing.Status == store.SignupApproved:
		return apierr.New("signup.username_approved", "já existe uma conta aprovada com este nome de usuário; confira o e-mail de definir senha ou entre no app")
	case existing.Status == store.SignupInvited && byEmail:
		return apierr.New("signup.email_invited", "já enviamos um convite para este e-mail; confira a caixa de entrada (e o spam) para definir a senha")
	case existing.Status == store.SignupInvited:
		return apierr.New("signup.username_invited", "já existe um convite enviado para este nome de usuário")
	case byEmail:
		return apierr.New("signup.email_pending", "já existe um pedido em análise com este e-mail")
	default:
		return apierr.New("signup.username_pending", "já existe um pedido em análise com este nome de usuário")
	}
}

// notify manda o pedido ao Telegram e guarda o id da mensagem.
func (s *signupService) notify(ctx context.Context, req store.SignupRequest) {
	messageID, err := s.cfg.Telegram.SendMessage(ctx, signupMessage(req), signupButtons(req.ID))
	if err != nil {
		log.Printf("cadastro: enviar pedido %s ao telegram: %v", req.ID, err)
		return
	}
	if err := s.signups.SetTelegramMessage(ctx, req.ID, messageID); err != nil {
		log.Printf("cadastro: %v", err)
	}
}

func signupButtons(id string) []telegram.Button {
	return []telegram.Button{
		{Text: "✅ Aprovar", Data: signupApproveData + id},
		{Text: "❌ Reprovar", Data: signupRejectData + id},
	}
}

// signupMessage é o texto do pedido no Telegram, em HTML.
func signupMessage(req store.SignupRequest) string {
	e := telegram.Escape
	var b strings.Builder
	if req.ExistingAccount {
		b.WriteString("<b>FFCom · pedido de acesso (já tem conta)</b>\n\n")
	} else {
		b.WriteString("<b>FFCom · pedido de cadastro</b>\n\n")
	}
	fmt.Fprintf(&b, "<b>Nome:</b> %s\n", e(req.FullName))
	if !req.ExistingAccount {
		fmt.Fprintf(&b, "<b>Usuário:</b> <code>%s</code>\n", e(req.Username))
	}
	fmt.Fprintf(&b, "<b>E-mail:</b> %s\n", e(req.Email))
	if !req.ExistingAccount {
		fmt.Fprintf(&b, "<b>Apelido:</b> %s\n", e(req.Nickname))
	}
	fmt.Fprintf(&b, "<b>Motivo:</b>\n<i>%s</i>\n\n", e(req.Reason))
	if note := emailAccountsNote(req); note != "" {
		b.WriteString(note + "\n\n")
	}
	fmt.Fprintf(&b, "Recebido em %s", req.CreatedAt.In(brasilia).Format("02/01/2006 15:04"))
	return b.String()
}

// emailAccountsNote conta a quem aprova o que a aprovação vai fazer com as
// contas do Authentik que já usam o e-mail do pedido, conferidas no envio.
// Importa sobretudo quando a pessoa não marcou "já tenho conta": aprovar
// põe no grupo a conta de quem é dono do e-mail, sem criar a pedida.
func emailAccountsNote(req store.SignupRequest) string {
	if req.EmailAccounts == nil {
		return ""
	}
	var accounts []string
	if *req.EmailAccounts != "" {
		accounts = strings.Split(*req.EmailAccounts, ", ")
	}
	e := telegram.Escape
	switch {
	case len(accounts) == 0 && req.ExistingAccount:
		return "⚠️ Diz já ter conta, mas nenhuma conta do Authentik usa este e-mail: aprovar vai falhar."
	case len(accounts) == 0:
		return ""
	case len(accounts) > 1:
		return fmt.Sprintf("⚠️ Este e-mail está em %d contas do Authentik (<code>%s</code>): aprovar vai parar; ponha a certa em ffcom-users pela UI.", len(accounts), e(*req.EmailAccounts))
	case req.ExistingAccount:
		return fmt.Sprintf("🔗 Conta existente: <code>%s</code>. Aprovar só adiciona ao grupo ffcom-users.", e(accounts[0]))
	}
	return fmt.Sprintf("🔗 Este e-mail já é da conta <code>%s</code> no Authentik. Aprovar adiciona essa conta ao grupo ffcom-users, sem criar o usuário pedido.", e(accounts[0]))
}

// decidedMessage é o pedido com a decisão no fim, sem botões.
func decidedMessage(req store.SignupRequest, at time.Time) string {
	by := "alguém"
	if req.DecidedBy != nil && *req.DecidedBy != "" {
		by = *req.DecidedBy
	}
	when := at.In(brasilia).Format("02/01 15:04")
	var b strings.Builder
	b.WriteString(signupMessage(req))
	b.WriteString("\n\n")
	if line, ok := invitationLine(req, by, when); ok {
		b.WriteString(line)
	} else if req.Status == store.SignupApproved && req.LinkedExisting {
		account := ""
		if req.AuthentikUsername != nil {
			account = " <code>" + telegram.Escape(*req.AuthentikUsername) + "</code>"
		}
		fmt.Fprintf(&b, "✅ <b>Aprovado</b> por %s em %s. Conta existente%s adicionada ao grupo ffcom-users; ela já tem senha, então nenhum e-mail foi enviado.", telegram.Escape(by), when, account)
	} else if req.Status == store.SignupApproved {
		fmt.Fprintf(&b, "✅ <b>Aprovado</b> por %s em %s. Conta criada no Authentik, no grupo ffcom-users.", telegram.Escape(by), when)
		if req.Failure != nil {
			fmt.Fprintf(&b, "\n⚠️ %s", telegram.Escape(*req.Failure))
		} else {
			b.WriteString(" E-mail de definir senha enviado.")
		}
	} else {
		fmt.Fprintf(&b, "❌ <b>Reprovado</b> por %s em %s.", telegram.Escape(by), when)
		if req.InvitationAlertedAt != nil {
			b.WriteString("\n⚠️ A pessoa já tinha criado a conta pelo convite. Reprovar não mexe nela: se ainda existir, desative-a pela UI do Authentik.")
		} else if linkMaybeOpen(req, at) {
			fmt.Fprintf(&b, "\n⚠️ Atenção: %s.", openLinkWarning)
		} else if req.InvitationExpiresAt != nil {
			b.WriteString(" Convite apagado no Authentik.")
		}
		if accessDoubtful(req) {
			fmt.Fprintf(&b, "\n⚠️ Atenção: %s.", accessWarning)
		}
	}
	return b.String()
}

// invitationLine é o fim da mensagem dos pedidos do modo convite: convidado,
// com o convite vencido ou aprovado pelo convite. ok falso nos outros casos.
func invitationLine(req store.SignupRequest, by, when string) (string, bool) {
	e := telegram.Escape
	until := ""
	if req.InvitationExpiresAt != nil {
		until = req.InvitationExpiresAt.In(brasilia).Format("02/01/2006 15:04")
	}
	switch {
	case req.Status == store.SignupInvited:
		return fmt.Sprintf("✉️ <b>Convite enviado para %s</b>, vale até %s (aprovado por %s). A conta nasce quando a pessoa definir a senha pelo link do e-mail.", e(req.Email), until, e(by)), true
	case req.Status == store.SignupExpired:
		return fmt.Sprintf("⌛ <b>Convite vencido</b> em %s sem a conta ser criada. Reenvie ou reprove.", until), true
	case req.Status == store.SignupApproved && !req.LinkedExisting && req.HadInvitation():
		account := ""
		if req.AuthentikUsername != nil {
			account = " <code>" + e(*req.AuthentikUsername) + "</code>"
		}
		return fmt.Sprintf("✅ <b>Aprovado</b> por %s. Conta%s criada pelo convite em %s, no grupo ffcom-users.", e(by), account, when), true
	}
	return "", false
}

// decidedButtons são os botões que ficam na mensagem depois de uma decisão:
// nenhum, exceto no modo convite.
func decidedButtons(req store.SignupRequest) []telegram.Button {
	switch req.Status {
	case store.SignupInvited:
		return []telegram.Button{
			{Text: "🔁 Reenviar", Data: signupResendData + req.ID},
			{Text: "🚫 Cancelar convite", Data: signupCancelData + req.ID},
		}
	case store.SignupExpired:
		return []telegram.Button{
			{Text: "🔁 Reenviar", Data: signupResendData + req.ID},
			{Text: "❌ Reprovar", Data: signupRejectData + req.ID},
		}
	}
	return nil
}

// updateMessage troca a mensagem do pedido pela versão com a decisão.
func (s *signupService) updateMessage(ctx context.Context, req store.SignupRequest) {
	if req.TelegramMessageID == nil {
		return
	}
	if err := s.cfg.Telegram.EditMessage(ctx, *req.TelegramMessageID, decidedMessage(req, s.now()), decidedButtons(req)); err != nil {
		log.Printf("cadastro: editar mensagem do pedido %s: %v", req.ID, err)
	}
}

// showFailure mostra na mensagem por que a aprovação falhou, mantendo os
// botões para tentar de novo ou reprovar. O aviso do clique pode não
// chegar a quem clicou (o monitor responde o clique antes de a aprovação
// terminar), então a mensagem é onde o motivo fica.
func (s *signupService) showFailure(ctx context.Context, req store.SignupRequest, reason string) {
	s.showPending(ctx, req, "⚠️ Não aprovado: "+telegram.Escape(reason)+". Clique de novo depois de resolver, ou reprove.")
}

// showPending mostra o pedido de volta a pendente, com line (HTML) no fim e
// os botões de aprovar e reprovar.
func (s *signupService) showPending(ctx context.Context, req store.SignupRequest, line string) {
	if req.TelegramMessageID == nil {
		return
	}
	text := signupMessage(req) + "\n\n" + line
	if err := s.cfg.Telegram.EditMessage(ctx, *req.TelegramMessageID, text, signupButtons(req.ID)); err != nil {
		log.Printf("cadastro: editar mensagem do pedido %s: %v", req.ID, err)
	}
}

// describeDecided conta o estado de um pedido que não pôde ser decidido
// agora, para o aviso do clique no Telegram.
func describeDecided(req store.SignupRequest) string {
	by := ""
	if req.DecidedBy != nil && *req.DecidedBy != "" {
		by = " por " + *req.DecidedBy
	}
	switch req.Status {
	case store.SignupApproved:
		return "Pedido já aprovado" + by
	case store.SignupRejected:
		return "Pedido já reprovado" + by
	case store.SignupApproving:
		if req.HadInvitation() {
			// Pode ser também um Reprovar, Cancelar ou Reenviar.
			return "Outra decisão deste pedido está em andamento"
		}
		return "Aprovação em andamento" + by
	case store.SignupInvited:
		return "Convite já enviado" + by
	case store.SignupExpired:
		return "Convite vencido; use Reenviar ou Reprovar"
	case store.SignupPending:
		return "Pedido pendente; use Aprovar ou Reprovar"
	}
	return "Pedido em outro estado: " + req.Status
}

// describeCurrent é describeDecided do pedido id como está agora.
func (s *signupService) describeCurrent(ctx context.Context, id string) string {
	current, err := s.signups.Get(ctx, id)
	if err != nil {
		return "Pedido não encontrado"
	}
	return describeDecided(current)
}

// approve cria a conta do pedido id no Authentik e devolve se aprovou e o
// aviso para quem clicou.
func (s *signupService) approve(ctx context.Context, id, by string) (bool, string) {
	req, err := s.signups.ClaimApproval(ctx, id, by)
	if errors.Is(err, store.ErrNotFound) {
		return false, s.describeCurrent(ctx, id)
	}
	if err != nil {
		log.Printf("cadastro: %v", err)
		return false, "Erro ao ler o pedido; tente de novo"
	}
	if s.cfg.inviteMode() {
		return s.approveByInvitation(ctx, req, "Convite enviado")
	}

	user, linked, err := s.resolveUser(ctx, req)
	if err == nil {
		err = s.addToGroup(ctx, user.PK)
	}
	if err != nil {
		return s.failApproval(ctx, req, err)
	}

	if linked {
		// Conta que já existia: tem senha, então não há e-mail a mandar. O
		// idioma do pedido não é gravado nela: a role da conta de serviço
		// não tem change_user, e o idioma dos e-mails vem da requisição.
		saveCtx, cancel := detached(ctx)
		defer cancel()
		done, err := s.signups.FinishApproval(saveCtx, req, user.PK, user.Username, true, nil)
		if err != nil {
			log.Printf("cadastro: concluir pedido %s: %v", id, err)
			return false, "Conta no grupo, mas o pedido não foi atualizado; confira os logs"
		}
		s.updateMessage(saveCtx, done)
		return true, "Aprovado; conta existente " + user.Username + " adicionada ao grupo"
	}

	var warning *string
	language := authentik.DefaultLanguage
	if req.Language != nil {
		language = *req.Language
	}
	if err := s.cfg.Authentik.SendRecoveryEmail(ctx, user.PK, s.cfg.RecoveryEmailStage, s.cfg.RecoveryTokenDuration, language); err != nil {
		log.Printf("cadastro: e-mail de senha do pedido %s: %v", id, err)
		w := "O e-mail de definir senha não saiu; envie pela UI do Authentik (usuário > Enviar link de recuperação)."
		warning = &w
	}
	// A conta já existe: registrar isso não depende do prazo do clique.
	saveCtx, cancel := detached(ctx)
	defer cancel()
	done, err := s.signups.FinishApproval(saveCtx, req, user.PK, user.Username, false, warning)
	if err != nil {
		log.Printf("cadastro: concluir pedido %s: %v", id, err)
		return false, "Conta criada, mas o pedido não foi atualizado; confira os logs"
	}
	s.updateMessage(saveCtx, done)
	if warning != nil {
		return true, "Aprovado, mas o e-mail de senha falhou"
	}
	return true, "Aprovado; e-mail de senha enviado"
}

// failApproval devolve a pendente o pedido em approving cuja aprovação
// falhou com err, mostra o motivo na mensagem e devolve o aviso do clique.
func (s *signupService) failApproval(ctx context.Context, req store.SignupRequest, err error) (bool, string) {
	log.Printf("cadastro: aprovar pedido %s: %v", req.ID, err)
	reason := approvalFailure(err)
	// O motivo guardado leva a dúvida desta tentativa e das anteriores: quem
	// for reprovar precisa saber que a conta pode ter ficado no grupo.
	stored := reason
	if errors.Is(err, errMaybeInGroup) || errors.Is(err, errAccountNotSaved) || accessDoubtful(req) {
		stored += "; " + store.SignupAccessDoubt
	}
	// A falha pode ser justamente o prazo do clique, e sem soltar a reserva o
	// pedido ficaria preso em approving.
	ctx, cancel := detached(ctx)
	defer cancel()
	if err := s.signups.ReleaseApproval(ctx, req, stored); errors.Is(err, store.ErrNotFound) {
		return false, s.describeCurrent(ctx, req.ID)
	} else if err != nil {
		log.Printf("cadastro: %v", err)
	}
	s.showFailure(ctx, req, stored)
	return false, "Não aprovado: " + reason
}

// approveByInvitation é a aprovação do modo convite, para o pedido já em
// approving. Conta que já existe (a do e-mail do pedido, ou a criada por um
// convite anterior deste pedido) é tratada como no modo legacy: entra no
// grupo e o pedido é concluído. Para conta nova, o nome de usuário é
// conferido de novo e o pedido ganha um convite, reaproveitando o que uma
// tentativa anterior tenha deixado no Authentik. sent é o aviso do clique
// quando o convite sai; sem o e-mail da pessoa, porque a resposta
// pode ir para log (a mensagem do grupo mostra para quem foi).
func (s *signupService) approveByInvitation(ctx context.Context, req store.SignupRequest, sent string) (bool, string) {
	user, linked, err := s.findUser(ctx, req)
	if err == nil && user != nil {
		err = s.addToGroup(ctx, user.PK)
	}
	if err != nil {
		return s.failApproval(ctx, req, err)
	}
	if user != nil {
		saveCtx, cancel := detached(ctx)
		defer cancel()
		done, err := s.signups.FinishApproval(saveCtx, req, user.PK, user.Username, linked, nil)
		if err != nil {
			log.Printf("cadastro: concluir pedido %s: %v", req.ID, err)
			return s.failApproval(ctx, req, errAccountNotSaved)
		}
		s.updateMessage(saveCtx, done)
		if linked {
			return true, "Aprovado; conta existente " + user.Username + " adicionada ao grupo"
		}
		return true, "Aprovado; a conta " + user.Username + " já tinha sido criada"
	}

	inv, req, err := s.ensureInvitation(ctx, req)
	if err != nil {
		return s.failApproval(ctx, req, err)
	}
	// O convite existe: registrá-lo não depende do prazo do clique.
	saveCtx, cancel := detached(ctx)
	defer cancel()
	done, err := s.signups.MarkInvited(saveCtx, req, inv.PK, *inv.Expires)
	if err != nil {
		log.Printf("cadastro: marcar pedido %s como convidado: %v", req.ID, err)
		return s.failApproval(ctx, req, errInvitationNotSaved)
	}
	s.updateMessage(saveCtx, done)
	return true, sent
}

// invitationName é o nome do convite do pedido id, com o
// prefixo de authentik.InvitationNamePrefix, e torna a criação idempotente.
func invitationName(id string) string {
	return authentik.InvitationNamePrefix + id
}

// ensureInvitation devolve o convite válido do pedido, criando-o se uma
// tentativa anterior não o tiver deixado no Authentik. O pedido volta como
// ficou no banco: antes de criar, a validade é gravada nele, para uma
// resposta perdida não esconder que pode haver um convite a apagar.
func (s *signupService) ensureInvitation(ctx context.Context, req store.SignupRequest) (authentik.Invitation, store.SignupRequest, error) {
	name := invitationName(req.ID)
	existing, err := s.cfg.Authentik.FindInvitationByName(ctx, name)
	if err != nil {
		return authentik.Invitation{}, req, err
	}
	if existing != nil && existing.Expires != nil && existing.Expires.After(s.now()) {
		return *existing, req, nil
	}
	expires := s.now().Add(s.cfg.inviteValidity()).Truncate(time.Second)
	// O pedido tinha um convite, e ele não está mais na lista: pode ter sido
	// aberto.
	var watchUntil *time.Time
	if req.InvitationExpiresAt != nil {
		watchUntil = s.openLinkUntil(req)
	}
	begun, err := s.signups.BeginInvitation(ctx, req, expires, watchUntil)
	if err != nil {
		return authentik.Invitation{}, req, err
	}
	req = begun
	locale := ""
	if req.Language != nil {
		locale = *req.Language
	}
	inv, err := s.cfg.Authentik.CreateInvitation(ctx, authentik.NewInvitation{
		Name:          name,
		Flow:          s.cfg.InviteFlow,
		Expires:       expires,
		Email:         req.Email,
		Username:      req.Username,
		DisplayName:   req.Nickname,
		SignupRequest: req.ID,
		Locale:        locale,
	})
	if errors.Is(err, authentik.ErrBadRequest) || errors.Is(err, authentik.ErrForbidden) {
		// O Authentik respondeu que não criou: não há link a apagar nem a
		// acompanhar. O do convite anterior, se houver, segue em watchUntil.
		saveCtx, cancel := detached(ctx)
		defer cancel()
		forgotten, forgetErr := s.signups.ForgetInvitation(saveCtx, req, nil)
		if forgetErr != nil {
			log.Printf("cadastro: esquecer convite recusado do pedido %s: %v", req.ID, forgetErr)
			return authentik.Invitation{}, req, err
		}
		return authentik.Invitation{}, forgotten, err
	}
	if err != nil {
		return authentik.Invitation{}, req, err
	}
	if inv.Expires == nil {
		return authentik.Invitation{}, req, errors.New("authentik: convite criado sem validade na resposta")
	}
	return inv, req, nil
}

// openLinkUntil é até quando acompanhar o pedido cujo convite sumiu sem o
// FFCom apagar, ou nil se já não há o que esperar. O link só abre dentro da
// validade, então o prazo conta dela quando já passou.
func (s *signupService) openLinkUntil(req store.SignupRequest) *time.Time {
	now := s.now()
	opened := now
	if req.InvitationExpiresAt != nil && req.InvitationExpiresAt.Before(now) {
		opened = *req.InvitationExpiresAt
	}
	until := opened.Add(lateAcceptWatch)
	if !until.After(now) {
		return nil
	}
	return &until
}

// linkMaybeOpen diz se, em at, a conta do pedido ainda pode aparecer por um
// link aberto antes de o convite ser apagado.
func linkMaybeOpen(req store.SignupRequest, at time.Time) bool {
	return req.InvitationWatchUntil != nil && req.InvitationWatchUntil.After(at) && req.InvitationAlertedAt == nil
}

// deleteInvitations apaga o convite do pedido no Authentik: o registrado no
// pedido e os que tiverem o nome dele (uma tentativa que caiu antes de
// gravar). Convite que já sumiu (usado ou vencido) não é erro, nem quando o
// Authentik responde 403 em vez de 404 (ver authentik.DeleteInvitation), mas
// quer dizer que o link pode ter sido aberto: watchUntil é até quando
// acompanhar o pedido por isso, ou nil.
func (s *signupService) deleteInvitations(ctx context.Context, req store.SignupRequest) (watchUntil *time.Time, err error) {
	name := invitationName(req.ID)
	gone := false
	if req.InvitationUUID != nil {
		deleted, err := s.cfg.Authentik.DeleteInvitation(ctx, *req.InvitationUUID, name)
		if err != nil {
			return nil, err
		}
		gone = !deleted
	}
	// Convite pedido cuja resposta se perdeu: ou aparece pelo nome, ou pode
	// ter sido aberto.
	unconfirmed := req.InvitationUUID == nil && req.InvitationExpiresAt != nil
	for range 5 {
		inv, err := s.cfg.Authentik.FindInvitationByName(ctx, name)
		if err != nil {
			return nil, err
		}
		if inv == nil {
			if gone || unconfirmed {
				return s.openLinkUntil(req), nil
			}
			return nil, nil
		}
		deleted, err := s.cfg.Authentik.DeleteInvitation(ctx, inv.PK, name)
		if err != nil {
			return nil, err
		}
		gone = gone || !deleted
		unconfirmed = false
	}
	return nil, errors.New("authentik: o convite continua na lista depois de apagado")
}

// findOurs procura a conta criada pelo convite do pedido (atributo
// ffcom_signup_request igual ao id), pelo nome de usuário e pelo e-mail.
// taken é a conta de outra pessoa que tomou o nome de usuário pedido, se
// houver e a nossa não existir.
func (s *signupService) findOurs(ctx context.Context, req store.SignupRequest) (ours, taken *authentik.User, err error) {
	isOurs := func(u authentik.User) bool {
		return u.Attributes["ffcom_signup_request"] == req.ID
	}
	if req.Username != "" {
		byUsername, err := s.cfg.Authentik.FindUsername(ctx, req.Username)
		if err != nil {
			return nil, nil, err
		}
		if byUsername != nil && isOurs(*byUsername) {
			return byUsername, nil, nil
		}
		taken = byUsername
	}
	byEmail, err := s.cfg.Authentik.FindByEmail(ctx, req.Email)
	if err != nil {
		return nil, nil, err
	}
	for _, u := range byEmail {
		if isOurs(u) {
			return &u, nil, nil
		}
	}
	return nil, taken, nil
}

// errApprovalBlocked marca as falhas de aprovação que dependem de alguém
// resolver no Authentik (conta desativada, e-mail em várias contas), cujo
// motivo vai inteiro para a mensagem.
var errApprovalBlocked = errors.New("aprovação bloqueada")

// errInvitationNotSaved e errAccountNotSaved são o que o Authentik já fez e
// o banco não gravou; aprovar de novo acha o convite ou a conta e conclui.
var (
	errInvitationNotSaved = fmt.Errorf("%w: o convite saiu, mas o pedido não foi gravado; aprove de novo para concluir", errApprovalBlocked)
	errAccountNotSaved    = fmt.Errorf("%w: a aprovação não foi gravada; aprove de novo para concluir", errApprovalBlocked)
)

// resolveUser acha a conta do Authentik que o pedido deve pôr no grupo e
// diz se ela já existia (linked). A ordem importa:
//
//  1. Uma conta com o atributo deste pedido é reaproveitada: uma aprovação
//     anterior a criou e o processo caiu antes de concluir.
//  2. Havendo uma conta com o e-mail do pedido, é ela, marcada a caixa "já
//     tenho conta" ou não; criar outra com o mesmo e-mail duplicaria a
//     pessoa na instância. Quem aprova vê na mensagem, desde o envio, que
//     é isso que vai acontecer (ver emailAccountsNote).
//  3. Mais de uma conta com o e-mail: não há como escolher com segurança.
//  4. Nenhuma: cria a pedida, se a pessoa não disse que já tinha conta.
func (s *signupService) resolveUser(ctx context.Context, req store.SignupRequest) (authentik.User, bool, error) {
	user, linked, err := s.findUser(ctx, req)
	if err != nil {
		return authentik.User{}, false, err
	}
	if user != nil {
		return *user, linked, nil
	}
	created, err := s.cfg.Authentik.CreateUser(ctx, authentik.NewUser{
		Username: req.Username,
		// O nome do Authentik é o que o FFCom exibe em todo lugar (servidores,
		// amigos, ideias), então vai o apelido; o nome completo fica nos
		// atributos e no pedido.
		Name:       req.Nickname,
		Email:      req.Email,
		Attributes: signupAttributes(req),
	})
	return created, false, err
}

// findUser é a parte de resolveUser que só procura (passos 1 a 3 e a
// conferência do nome de usuário do passo 4): devolve a conta a usar, nil
// sem erro quando a pedida precisa ser criada, ou o erro que impede a
// aprovação. O modo convite usa direto, criando um convite em vez do
// usuário.
func (s *signupService) findUser(ctx context.Context, req store.SignupRequest) (*authentik.User, bool, error) {
	ours := func(u authentik.User) bool {
		return u.Attributes["ffcom_signup_request"] == req.ID
	}
	byEmail, err := s.cfg.Authentik.FindByEmail(ctx, req.Email)
	if err != nil {
		return nil, false, err
	}
	for _, u := range byEmail {
		if ours(u) {
			return &u, false, nil
		}
	}
	switch {
	case len(byEmail) > 1:
		names := make([]string, 0, len(byEmail))
		for _, u := range byEmail {
			names = append(names, u.Username)
		}
		return nil, false, fmt.Errorf("%w: o e-mail está em %d contas do Authentik (%s); ponha a certa em ffcom-users pela UI e reprove", errApprovalBlocked, len(byEmail), strings.Join(names, ", "))
	case len(byEmail) == 1:
		u := byEmail[0]
		if u.IsServiceAccount() {
			return nil, false, fmt.Errorf("%w: o e-mail é da conta de serviço %s", errApprovalBlocked, u.Username)
		}
		if !u.IsActive {
			return nil, false, fmt.Errorf("%w: a conta %s está desativada no Authentik", errApprovalBlocked, u.Username)
		}
		return &u, true, nil
	case req.ExistingAccount:
		return nil, false, fmt.Errorf("%w: nenhuma conta do Authentik usa este e-mail", errApprovalBlocked)
	}

	byUsername, err := s.cfg.Authentik.FindUsername(ctx, req.Username)
	if err != nil {
		return nil, false, err
	}
	if byUsername != nil && ours(*byUsername) {
		return byUsername, false, nil
	}
	if byUsername != nil {
		return nil, false, fmt.Errorf("%w: nome de usuário %s já existe no Authentik", authentik.ErrUserExists, byUsername.Username)
	}
	return nil, false, nil
}

// signupAttributes são os atributos do usuário criado pela aprovação. Com o
// idioma do pedido, settings.locale já nasce nele (criar já é permitido à
// conta de serviço; alterar depois não é). O e-mail de definir senha não
// depende disso, porque leva o idioma no Accept-Language (ver
// authentik.Client.SendRecoveryEmail), mas o settings.locale vale para o que
// o Authentik mandar fora de uma requisição HTTP.
func signupAttributes(req store.SignupRequest) map[string]any {
	attrs := map[string]any{
		"ffcom_signup_request": req.ID,
		"ffcom_full_name":      req.FullName,
	}
	if req.Language != nil {
		attrs["settings"] = map[string]any{"locale": *req.Language}
	}
	return attrs
}

// errMaybeInGroup é a falha ao pôr no grupo em que o Authentik pode ter
// atendido o pedido: a resposta se perdeu ou veio um erro 5xx.
var errMaybeInGroup = errors.New("a conta pode ter entrado no grupo")

func (s *signupService) addToGroup(ctx context.Context, userPK int64) error {
	group, err := s.cfg.Authentik.GroupUUID(ctx, s.cfg.UsersGroup)
	if err != nil {
		return err
	}
	err = s.cfg.Authentik.AddToGroup(ctx, group, userPK)
	if err == nil || errors.Is(err, authentik.ErrForbidden) || errors.Is(err, authentik.ErrNotFound) || errors.Is(err, authentik.ErrBadRequest) {
		return err
	}
	return fmt.Errorf("%w: %w", errMaybeInGroup, err)
}

// approvalFailure resume o erro da aprovação para o Telegram (o aviso do
// clique aceita até 200 caracteres).
func approvalFailure(err error) string {
	for _, known := range []error{authentik.ErrUserExists, errApprovalBlocked} {
		if errors.Is(err, known) {
			msg := strings.TrimPrefix(err.Error(), known.Error()+": ")
			return truncateRunes(msg, 150)
		}
	}
	return "falha ao falar com o Authentik; tente de novo em instantes"
}

// reject reprova o pedido id e devolve se reprovou e o aviso para quem
// clicou.
func (s *signupService) reject(ctx context.Context, id, by string) (bool, string) {
	cur, err := s.signups.Get(ctx, id)
	if err != nil {
		return false, "Pedido não encontrado"
	}
	if !s.cfg.inviteMode() && !cur.HadInvitation() {
		// Nunca houve convite: nada a conferir no Authentik.
		if cur.Status != store.SignupPending {
			return false, describeDecided(cur)
		}
		return s.finishReject(ctx, cur, by, nil)
	}
	// O convite sai do Authentik antes, para não sobrar um link que cria a
	// conta de quem foi reprovado. Vale também para o pendente: o convite de
	// uma aprovação cuja resposta se perdeu está vivo sem o pedido saber.
	claimed, watchUntil, refusal := s.withdrawInvitation(ctx, cur)
	if refusal != "" {
		return false, refusal
	}
	saveCtx, cancel := detached(ctx)
	defer cancel()
	ok, message := s.finishReject(saveCtx, claimed, by, watchUntil)
	if !ok {
		s.restoreDecision(saveCtx, claimed, cur)
	}
	return ok, message
}

// finishReject grava a reprovação do pedido cur, já sem convite.
func (s *signupService) finishReject(ctx context.Context, cur store.SignupRequest, by string, watchUntil *time.Time) (bool, string) {
	req, err := s.signups.Reject(ctx, cur, by, watchUntil)
	if errors.Is(err, store.ErrNotFound) {
		return false, s.describeCurrent(ctx, cur.ID)
	}
	if err != nil {
		log.Printf("cadastro: %v", err)
		return false, "Erro ao reprovar; tente de novo"
	}
	s.updateMessage(ctx, req)
	if req.InvitationAlertedAt != nil {
		return true, "Reprovado, mas a conta criada pelo convite não foi alterada; desative-a pela UI do Authentik"
	}
	if linkMaybeOpen(req, s.now()) {
		return true, "Reprovado, mas " + openLinkWarning
	}
	if accessDoubtful(req) {
		return true, "Reprovado, mas " + accessWarning
	}
	return true, "Reprovado"
}

// isInvitationOpen diz se o pedido tem um convite em aberto ou vencido.
func isInvitationOpen(req store.SignupRequest) bool {
	return req.Status == store.SignupInvited || req.Status == store.SignupExpired
}

// withdrawInvitation reserva o pedido cur e apaga o convite dele, para
// reprovar ou cancelar. A reserva vem antes de falar com o Authentik: sem
// ela, um Reenviar no meio criaria um convite que ninguém apagaria. Se a
// conta já existe, conclui o pedido em vez disso, a não ser que o grupo já
// tenha sido avisado dela: aí a decisão é sobre a conta, e vale. refusal não vazio é o aviso
// a quem clicou de que não deu, com a reserva já solta; senão, quem chama
// decide o pedido claimed, com watchUntil como em deleteInvitations.
func (s *signupService) withdrawInvitation(ctx context.Context, cur store.SignupRequest) (claimed store.SignupRequest, watchUntil *time.Time, refusal string) {
	claimed, err := s.signups.ClaimDecision(ctx, cur)
	if errors.Is(err, store.ErrNotFound) {
		return cur, nil, s.describeCurrent(ctx, cur.ID)
	}
	if err != nil {
		log.Printf("cadastro: %v", err)
		return cur, nil, "Erro ao ler o pedido; tente de novo"
	}
	ours, _, err := s.findOurs(ctx, claimed)
	if err != nil {
		log.Printf("cadastro: procurar conta do pedido %s: %v", cur.ID, err)
		s.restoreDecision(ctx, claimed, cur)
		return cur, nil, "Não deu para falar com o Authentik; tente de novo"
	}
	alerted := claimed.InvitationAlertedAt != nil
	if ours != nil && !alerted {
		saveCtx, cancel := detached(ctx)
		defer cancel()
		if done, err := s.signups.FinishApproval(saveCtx, claimed, ours.PK, ours.Username, false, nil); err == nil {
			s.updateMessage(saveCtx, done)
		} else {
			log.Printf("cadastro: concluir pedido %s: %v", cur.ID, err)
			s.restoreDecision(ctx, claimed, cur)
		}
		return cur, nil, "A pessoa já criou a conta " + ours.Username + " pelo convite; remova pela UI do Authentik se precisar"
	}
	watchUntil, err = s.deleteInvitations(ctx, claimed)
	if err != nil {
		log.Printf("cadastro: apagar convite do pedido %s: %v", cur.ID, err)
		s.restoreDecision(ctx, claimed, cur)
		return cur, nil, "Não deu para apagar o convite no Authentik; tente de novo"
	}
	if alerted {
		// O convite sumiu porque a conta foi criada, e o aviso dela já foi
		// dado: não há outro link a acompanhar.
		watchUntil = nil
	}
	return claimed, watchUntil, ""
}

// restoreDecision solta a reserva claimed, devolvendo o pedido ao estado em
// que estava em prev. Uma reserva esquecida por um processo que morreu volta
// ao estado que o convite indica.
func (s *signupService) restoreDecision(ctx context.Context, claimed, prev store.SignupRequest) {
	status := prev.Status
	if status == store.SignupApproving {
		status = store.SignupPending
		if prev.InvitationUUID != nil {
			status = store.SignupInvited
		}
	}
	ctx, cancel := detached(ctx)
	defer cancel()
	if err := s.signups.RestoreDecision(ctx, claimed, status); err != nil && !errors.Is(err, store.ErrNotFound) {
		log.Printf("cadastro: soltar pedido %s: %v", claimed.ID, err)
	}
}

// resend troca o convite do pedido id por um novo (o anterior é apagado) e
// devolve se reenviou e o aviso para quem clicou. Se a conta já existir, o
// pedido é concluído; se o nome de usuário tiver sido tomado, o pedido
// volta a pendente com o motivo, como numa aprovação que falha.
func (s *signupService) resend(ctx context.Context, id, by string) (bool, string) {
	if !s.cfg.inviteMode() {
		return false, "O modo convite está desligado neste servidor"
	}
	req, err := s.signups.ClaimResend(ctx, id, by)
	if errors.Is(err, store.ErrNotFound) {
		return false, s.refuseStale(ctx, id)
	}
	if err != nil {
		log.Printf("cadastro: %v", err)
		return false, "Erro ao ler o pedido; tente de novo"
	}
	watchUntil, err := s.deleteInvitations(ctx, req)
	if err != nil {
		return s.failApproval(ctx, req, err)
	}
	saveCtx, cancel := detached(ctx)
	defer cancel()
	forgotten, err := s.signups.ForgetInvitation(saveCtx, req, watchUntil)
	if err != nil {
		return s.failApproval(ctx, req, err)
	}
	return s.approveByInvitation(ctx, forgotten, "Convite reenviado")
}

// cancelInvitation apaga o convite do pedido id e o devolve a pendente,
// para quem decide aprovar de novo mais tarde ou reprovar.
func (s *signupService) cancelInvitation(ctx context.Context, id, by string) (bool, string) {
	cur, err := s.signups.Get(ctx, id)
	if err != nil {
		return false, "Pedido não encontrado"
	}
	// Em approving, só a reserva esquecida passa por ClaimDecision.
	if !isInvitationOpen(cur) && (cur.Status != store.SignupApproving || !cur.HadInvitation()) {
		return false, s.refuseStale(ctx, id)
	}
	claimed, watchUntil, refusal := s.withdrawInvitation(ctx, cur)
	if refusal != "" {
		return false, refusal
	}
	saveCtx, cancel := detached(ctx)
	defer cancel()
	when := s.now().In(brasilia).Format("02/01 15:04")
	reason := "convite cancelado por " + by + " em " + when
	if accessDoubtful(claimed) {
		reason += "; " + store.SignupAccessDoubt
	}
	done, err := s.signups.ReopenInvited(saveCtx, claimed, reason, watchUntil)
	if errors.Is(err, store.ErrNotFound) {
		return false, s.describeCurrent(saveCtx, id)
	}
	if err != nil {
		log.Printf("cadastro: %v", err)
		s.restoreDecision(saveCtx, claimed, cur)
		return false, "Convite apagado, mas o pedido não foi atualizado; confira os logs"
	}
	line := fmt.Sprintf("🚫 <b>Convite cancelado</b> por %s em %s. Aprove para mandar outro, ou reprove.", telegram.Escape(by), when)
	message := "Convite cancelado"
	if linkMaybeOpen(done, s.now()) {
		line += "\n⚠️ Atenção: " + openLinkWarning + "."
		message += ", mas " + openLinkWarning
	}
	if accessDoubtful(done) {
		line += "\n⚠️ Antes de reprovar: " + accessWarning + "."
	}
	s.showPending(saveCtx, done, line)
	return true, message
}

// registerSignupDecision monta no listener interno a rota pela qual o
// a3s-network-monitor repassa o clique nos botões:
//
//	POST /internal/signup-requests/{id}/decision
//	X-FFCom-Secret: <SIGNUP_DECISION_SECRET>
//	{"decision": "approve" | "reject" | "resend" | "cancel", "by": "@quem_clicou"}
//
// resend (novo convite) e cancel (apaga o convite e volta a pendente) são
// os botões do modo convite.
//
// Responde 200 com {"ok": bool, "message": "..."} sempre que o pedido foi
// tratado, inclusive quando a aprovação falhou; message cabe no aviso do
// answerCallbackQuery. A mensagem do Telegram é editada aqui mesmo.
func registerSignupDecision(mux *http.ServeMux, db *store.Store, cfg SignupConfig) {
	s := newSignupService(db, cfg)
	mux.HandleFunc("POST /internal/signup-requests/{id}/decision", func(w http.ResponseWriter, r *http.Request) {
		secret := r.Header.Get("X-FFCom-Secret")
		if cfg.DecisionSecret == "" || subtle.ConstantTimeCompare([]byte(secret), []byte(cfg.DecisionSecret)) != 1 {
			apierr.Write(w, http.StatusUnauthorized, "auth.secret_invalid", "segredo inválido")
			return
		}
		id := r.PathValue("id")
		if !uuidPattern.MatchString(id) {
			writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "message": "Pedido não encontrado"})
			return
		}
		var body struct {
			Decision string `json:"decision"`
			By       string `json:"by"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&body); err != nil {
			apierr.Write(w, http.StatusBadRequest, "common.invalid_body", "corpo da requisição inválido")
			return
		}
		by, _ := cleanLine(body.By, 0, 64)
		if by == "" {
			by = "Telegram"
		}
		// O aviso do clique precisa sair antes de o Telegram desistir; as
		// chamadas ao Authentik levam segundos.
		ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
		defer cancel()
		var ok bool
		var message string
		switch body.Decision {
		case "approve":
			ok, message = s.approve(ctx, id, by)
		case "reject":
			ok, message = s.reject(ctx, id, by)
		case "resend":
			ok, message = s.resend(ctx, id, by)
		case "cancel":
			ok, message = s.cancelInvitation(ctx, id, by)
		default:
			apierr.Write(w, http.StatusBadRequest, "signup.decision_invalid", "decision deve ser approve, reject, resend ou cancel")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": ok, "message": message})
	})
}

// pollInvitations acompanha os pedidos do modo convite: conclui os que já têm
// a conta criada pelo convite, mesmo depois de vencido, devolve a pendente os
// cujo nome de usuário foi tomado por outra conta, marca vencidos os que
// passaram da validade e avisa da conta que apareceu com o pedido cancelado,
// reprovado ou ainda pendente.
func (s *signupService) pollInvitations(ctx context.Context) {
	now := s.now()
	followed, err := s.signups.ListFollowed(ctx, now, now.Add(-lateAcceptWatch), 100)
	if err != nil {
		log.Printf("cadastro: %v", err)
		return
	}
	for _, req := range followed {
		s.checkInvitation(ctx, req)
	}
}

// checkInvitation confere no Authentik o pedido req, como lido da lista. Toda
// mudança só vale se ele ainda estiver assim: ErrNotFound quer dizer que
// alguém clicou nesse meio-tempo, e a próxima volta vê o resultado.
func (s *signupService) checkInvitation(ctx context.Context, req store.SignupRequest) {
	// Marca antes de conferir, para um pedido que sempre falha não segurar a
	// vez dos outros.
	if err := s.signups.MarkChecked(ctx, req.ID); err != nil {
		log.Printf("cadastro: %v", err)
	}
	ours, taken, err := s.findOurs(ctx, req)
	if err != nil {
		log.Printf("cadastro: acompanhar convite do pedido %s: %v", req.ID, err)
		return
	}
	expired := req.InvitationExpiresAt != nil && s.now().After(req.InvitationExpiresAt.Add(invitationExpiryGrace))
	switch {
	case ours != nil && isInvitationOpen(req):
		done, err := s.signups.FinishApproval(ctx, req, ours.PK, ours.Username, false, nil)
		if errors.Is(err, store.ErrNotFound) {
			return
		}
		if err != nil {
			log.Printf("cadastro: concluir pedido %s: %v", req.ID, err)
			return
		}
		// Um Reenviar feito com a pessoa já no meio do flow deixa um convite
		// a mais; ele não serve para mais nada.
		if _, err := s.deleteInvitations(ctx, done); err != nil {
			log.Printf("cadastro: apagar convite que sobrou do pedido %s: %v", req.ID, err)
		}
		s.updateMessage(ctx, done)
	case ours != nil:
		s.alertLateAccount(ctx, req, *ours)
	case taken != nil && req.Status == store.SignupInvited:
		s.reopenTaken(ctx, req, taken.Username)
	case expired && req.Status == store.SignupInvited:
		done, err := s.signups.MarkExpired(ctx, req)
		if errors.Is(err, store.ErrNotFound) {
			return
		}
		if err != nil {
			log.Printf("cadastro: %v", err)
			return
		}
		s.updateMessage(ctx, done)
	}
}

// reopenTaken apaga o convite do pedido convidado cur, cujo nome de usuário
// foi tomado pela conta username, e o devolve a pendente com o motivo.
func (s *signupService) reopenTaken(ctx context.Context, cur store.SignupRequest, username string) {
	claimed, err := s.signups.ClaimDecision(ctx, cur)
	if errors.Is(err, store.ErrNotFound) {
		return
	}
	if err != nil {
		log.Printf("cadastro: %v", err)
		return
	}
	watchUntil, err := s.deleteInvitations(ctx, claimed)
	if err != nil {
		log.Printf("cadastro: apagar convite do pedido %s: %v", cur.ID, err)
		s.restoreDecision(ctx, claimed, cur)
		return
	}
	reason := fmt.Sprintf("o nome de usuário %s foi tomado por outra conta do Authentik antes de a pessoa aceitar o convite", username)
	saveCtx, cancel := detached(ctx)
	defer cancel()
	done, err := s.signups.ReopenInvited(saveCtx, claimed, reason, watchUntil)
	if err != nil {
		log.Printf("cadastro: %v", err)
		s.restoreDecision(saveCtx, claimed, cur)
		return
	}
	s.showFailure(saveCtx, done, reason)
}

// accessWarning é o aviso a quem reprova um pedido em accessDoubtful: reprovar
// não tira a conta do grupo.
const accessWarning = store.SignupAccessDoubt + "; confira na UI do Authentik"

// accessDoubtful diz se uma aprovação anterior deste pedido, interrompida ou
// sem resposta do Authentik, pode ter posto a conta no grupo.
func accessDoubtful(req store.SignupRequest) bool {
	return req.Failure != nil && strings.Contains(*req.Failure, store.SignupAccessDoubt)
}

// releaseStuck devolve a pendente os pedidos presos em approving: o processo
// caiu, ou o banco falhou, no meio de uma decisão. Não dá para saber até onde
// ela foi, então quem decide clica de novo. Aprovar aproveita a conta ou o
// convite que já exista, e Reprovar apaga o convite.
func (s *signupService) releaseStuck(ctx context.Context) {
	stuck, err := s.signups.ListStuck(ctx, 100)
	if err != nil {
		log.Printf("cadastro: %v", err)
		return
	}
	for _, req := range stuck {
		s.releaseOne(ctx, req)
	}
}

// releaseOne solta o pedido req, como lido da lista de presos.
func (s *signupService) releaseOne(ctx context.Context, req store.SignupRequest) {
	done, err := s.signups.ReleaseStuck(ctx, req, store.SignupInterrupted)
	if errors.Is(err, store.ErrNotFound) {
		return
	}
	if err != nil {
		log.Printf("cadastro: %v", err)
		return
	}
	log.Printf("cadastro: pedido %s estava preso em approving e voltou a pendente", req.ID)
	s.refreshPending(ctx, done)
}

// refreshPending refaz a mensagem do pedido pendente req. Ninguém reserva o
// pedido para isso, então uma decisão tomada enquanto a edição não chegava
// ao Telegram teria a mensagem dela trocada pela velha: relê o pedido e, se ele
// mudou, mostra como ficou. Em approving, quem decide ainda vai editar.
func (s *signupService) refreshPending(ctx context.Context, req store.SignupRequest) {
	s.showPending(ctx, req, s.pendingLine(req))
	cur, err := s.signups.Get(ctx, req.ID)
	if err != nil {
		log.Printf("cadastro: %v", err)
		return
	}
	switch {
	case cur.Status == store.SignupApproving || cur.UpdatedAt.Equal(req.UpdatedAt):
	case cur.Status == store.SignupPending:
		s.showPending(ctx, cur, s.pendingLine(cur))
	default:
		s.updateMessage(ctx, cur)
	}
}

// pendingLine é o fim da mensagem do pedido pendente: o motivo de ele estar
// assim e o que convém saber antes de decidir.
func (s *signupService) pendingLine(req store.SignupRequest) string {
	line := "⚠️ Pedido pendente"
	if req.Failure != nil {
		line += ": " + telegram.Escape(*req.Failure)
	}
	line += ". Aprove ou reprove."
	if req.InvitationAlertedAt != nil {
		// O convite já foi usado: não há link nem convite a comentar.
		return line + "\n⚠️ A pessoa já criou a conta pelo convite. Aprovar aceita a conta; reprovar não mexe nela."
	}
	if accessDoubtful(req) {
		line += "\n⚠️ Antes de reprovar: " + accessWarning + "."
	}
	if req.InvitationExpiresAt != nil && req.InvitationExpiresAt.After(s.now()) {
		line += "\n⚠️ Pode haver um convite ainda valendo; reprovar o apaga."
	}
	if linkMaybeOpen(req, s.now()) {
		line += "\n⚠️ Atenção: " + openLinkWarning + "."
	}
	return line
}

// refuseStale é o aviso de que Reenviar ou Cancelar não vale para o pedido
// id. Se ele estiver pendente, a mensagem ficou com botões velhos (a edição
// falhou quando ele mudou), e é refeita com Aprovar e Reprovar.
func (s *signupService) refuseStale(ctx context.Context, id string) string {
	cur, err := s.signups.Get(ctx, id)
	if err != nil {
		return "Pedido não encontrado"
	}
	if cur.Status == store.SignupPending {
		s.refreshPending(ctx, cur)
	}
	return describeDecided(cur)
}

// alertLateAccount avisa no grupo, uma vez só, que a pessoa criou a conta
// pelo convite com o pedido cur reprovado ou pendente: o link já estava
// aberto quando o pedido foi decidido, ou o convite saiu sem o pedido ficar
// convidado. A
// conta não é tocada: quem decide é gente, pela UI do Authentik.
func (s *signupService) alertLateAccount(ctx context.Context, cur store.SignupRequest, account authentik.User) {
	claimed, err := s.signups.ClaimLateAlert(ctx, cur)
	if errors.Is(err, store.ErrNotFound) {
		return
	}
	if err != nil {
		log.Printf("cadastro: %v", err)
		return
	}
	e := telegram.Escape
	title, what, next := "conta criada depois da decisão", "foi reprovado com o link do convite já aberto", ""
	if cur.Status == store.SignupPending {
		what, next = "foi devolvido a pendente com o link do convite já aberto", " Para aceitar a conta, clique em Aprovar no pedido."
		if cur.InvitationExpiresAt != nil {
			// Cancelar apaga a validade; com ela, o convite ainda valia.
			title, what = "conta criada com o pedido pendente", "está pendente, mas um convite dele continuava valendo"
		}
	}
	text := fmt.Sprintf("⚠️ <b>FFCom · %s</b>\n\nO pedido de %s %s, e a pessoa criou a conta <code>%s</code>, no grupo ffcom-users. Nada foi alterado: se ela não deve entrar, desative a conta pela UI do Authentik.%s",
		title, e(cur.FullName), what, e(account.Username), next)
	if _, err := s.cfg.Telegram.SendMessage(ctx, text, nil); err != nil {
		log.Printf("cadastro: avisar da conta do pedido %s: %v", cur.ID, err)
		saveCtx, cancel := detached(ctx)
		defer cancel()
		if err := s.signups.ReleaseLateAlert(saveCtx, claimed); err != nil {
			log.Printf("cadastro: %v", err)
		}
	}
}

// RunSignupNotifier reenvia ao Telegram, a cada interval, os pedidos cujo
// envio falhou na hora do cadastro (Telegram fora do ar ou limite de
// mensagens), solta os que ficaram presos no meio de uma decisão
// (releaseStuck, nos dois modos) e acompanha os convites do modo convite
// (pollInvitations).
// Pedidos que passaram pelo modo convite continuam acompanhados mesmo se o
// servidor voltar ao modo legacy.
func RunSignupNotifier(ctx context.Context, db *store.Store, cfg SignupConfig, interval time.Duration) {
	s := newSignupService(db, cfg)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			pending, err := s.signups.ListUnsent(ctx, s.now().Add(-2*time.Minute), 5)
			if err != nil {
				log.Printf("cadastro: %v", err)
				continue
			}
			for _, req := range pending {
				s.notify(ctx, req)
			}
			s.releaseStuck(ctx)
			s.pollInvitations(ctx)
		}
	}
}
