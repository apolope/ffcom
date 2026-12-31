package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Status de um pedido de cadastro (coluna signup_requests.status, ver
// migrations 0011_signup_requests e 0017_signup_invite). invited e expired
// só aparecem no modo convite (SIGNUP_MODE=invite).
const (
	SignupPending   = "pending"
	SignupApproving = "approving"
	SignupInvited   = "invited"
	SignupExpired   = "expired"
	SignupApproved  = "approved"
	SignupRejected  = "rejected"
)

// signupApprovalStale é quanto tempo um pedido pode ficar em approving antes
// de um clique novo poder retomá-lo (o processo morreu no meio da
// aprovação). As chamadas ao Authentik levam segundos.
const signupApprovalStale = 5 * time.Minute

// SignupAccessDoubt é o trecho de failure que marca o pedido cuja conta pode
// já ter entrado no grupo sem a aprovação ser concluída. Fica no pedido até
// ele ser aprovado ou convidado, mesmo que outra tentativa falhe por outro
// motivo.
const SignupAccessDoubt = "a conta pode já estar em ffcom-users"

// SignupInterrupted é o motivo do pedido cuja decisão ficou presa em
// approving. Não dá para saber até onde ela foi.
const SignupInterrupted = "a decisão anterior foi interrompida antes de terminar; " + SignupAccessDoubt

// markInterrupted é o trecho de SET de quem retoma uma reserva esquecida
// antes de o notificador a soltar (parâmetro %s, com SignupInterrupted).
const markInterrupted = `failure = CASE WHEN status = 'approving' THEN %s::text ELSE failure END`

// SignupRequest é um pedido de cadastro feito pela home page.
type SignupRequest struct {
	ID       string
	FullName string
	// Username e Nickname ficam vazios quando ExistingAccount: a pessoa já
	// tem conta no Authentik e a aprovação só a põe no grupo.
	Username        string
	Email           string
	Nickname        string
	Reason          string
	ExistingAccount bool
	// EmailAccounts são as contas do Authentik com o e-mail do pedido,
	// conferidas no envio (ver migration 0012); nil se não deu para
	// conferir.
	EmailAccounts     *string
	Status            string
	ClientIP          string
	TelegramMessageID *int64
	DecidedBy         *string
	DecidedAt         *time.Time
	Failure           *string
	AuthentikUserPK   *int64
	AuthentikUsername *string
	// LinkedExisting diz que a aprovação usou uma conta que já existia.
	LinkedExisting bool
	// Language é o idioma do site quando o pedido foi feito (um de
	// SupportedLanguages), ou nil.
	Language *string
	// InvitationUUID e InvitationExpiresAt são o convite do Authentik no
	// modo convite (nil no modo legacy). O uuid é o token do link: não vai
	// para log nem para o Telegram. Validade sem uuid é convite pedido cuja
	// resposta se perdeu: ele pode existir no Authentik.
	InvitationUUID      *string
	InvitationExpiresAt *time.Time
	// InvitationWatchUntil é até quando a conta ainda pode aparecer por um
	// link aberto antes de o convite ser apagado, e InvitationAlertedAt,
	// quando o Telegram foi avisado de que ela apareceu.
	InvitationWatchUntil *time.Time
	InvitationAlertedAt  *time.Time
	CreatedAt            time.Time
	UpdatedAt            time.Time
}

// HadInvitation diz se o pedido já passou pelo modo convite, mesmo que o
// convite não tenha chegado a ser confirmado ou já tenha sido apagado.
func (r SignupRequest) HadInvitation() bool {
	return r.InvitationUUID != nil || r.InvitationExpiresAt != nil || r.InvitationWatchUntil != nil
}

// NewSignup são os campos que a pessoa preenche no formulário, já
// validados e normalizados pelo handler.
type NewSignup struct {
	FullName        string
	Username        string
	Email           string
	Nickname        string
	Reason          string
	ExistingAccount bool
	EmailAccounts   *string
	ClientIP        string
	Language        *string
}

type SignupStore struct {
	pool *pgxpool.Pool
}

const signupColumns = `id, full_name, coalesce(username, ''), email, coalesce(nickname, ''), reason,
	existing_account, email_accounts, status, client_ip, telegram_message_id, decided_by, decided_at,
	failure, authentik_user_pk, authentik_username, linked_existing, language,
	invitation_uuid::text, invitation_expires_at, invitation_watch_until, invitation_alerted_at,
	created_at, updated_at`

func scanSignup(row pgx.Row) (SignupRequest, error) {
	var s SignupRequest
	err := row.Scan(&s.ID, &s.FullName, &s.Username, &s.Email, &s.Nickname, &s.Reason,
		&s.ExistingAccount, &s.EmailAccounts, &s.Status, &s.ClientIP, &s.TelegramMessageID, &s.DecidedBy, &s.DecidedAt,
		&s.Failure, &s.AuthentikUserPK, &s.AuthentikUsername, &s.LinkedExisting, &s.Language,
		&s.InvitationUUID, &s.InvitationExpiresAt, &s.InvitationWatchUntil, &s.InvitationAlertedAt,
		&s.CreatedAt, &s.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return SignupRequest{}, ErrNotFound
	}
	return s, err
}

// Create grava um pedido novo. ErrConflict quando já há um pedido em
// aberto com o mesmo e-mail ou nome de usuário.
func (s *SignupStore) Create(ctx context.Context, n NewSignup) (SignupRequest, error) {
	query := `
		INSERT INTO signup_requests (full_name, username, email, nickname, reason, existing_account, email_accounts, client_ip, language)
		VALUES ($1, NULLIF($2, ''), $3, NULLIF($4, ''), $5, $6, $7, $8, $9)
		RETURNING ` + signupColumns
	req, err := scanSignup(s.pool.QueryRow(ctx, query, n.FullName, n.Username, n.Email, n.Nickname, n.Reason,
		n.ExistingAccount, n.EmailAccounts, n.ClientIP, n.Language))
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return SignupRequest{}, ErrConflict
	}
	if err != nil {
		return SignupRequest{}, fmt.Errorf("signups: criar: %w", err)
	}
	return req, nil
}

// Get devolve o pedido id (ErrNotFound se não existir).
func (s *SignupStore) Get(ctx context.Context, id string) (SignupRequest, error) {
	req, err := scanSignup(s.pool.QueryRow(ctx, `SELECT `+signupColumns+` FROM signup_requests WHERE id = $1`, id))
	if err != nil && !errors.Is(err, ErrNotFound) {
		return SignupRequest{}, fmt.Errorf("signups: get: %w", err)
	}
	return req, err
}

// OpenOrApprovedFor devolve o pedido em aberto ou aprovado mais recente com
// o e-mail ou o nome de usuário informados (ErrNotFound se não houver).
// Reprovados não contam: a pessoa pode pedir de novo. username vazio (quem
// já tem conta) só confere o e-mail.
func (s *SignupStore) OpenOrApprovedFor(ctx context.Context, email, username string) (SignupRequest, error) {
	query := `SELECT ` + signupColumns + ` FROM signup_requests
		WHERE (email = $1 OR username = $2) AND status <> 'rejected'
		ORDER BY created_at DESC LIMIT 1`
	req, err := scanSignup(s.pool.QueryRow(ctx, query, email, username))
	if err != nil && !errors.Is(err, ErrNotFound) {
		return SignupRequest{}, fmt.Errorf("signups: buscar por e-mail/usuário: %w", err)
	}
	return req, err
}

// CountSince conta os pedidos feitos desde since, todos (clientIP vazio) ou
// só os vindos de clientIP.
func (s *SignupStore) CountSince(ctx context.Context, clientIP string, since time.Time) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `
		SELECT count(*) FROM signup_requests
		WHERE created_at >= $1 AND ($2 = '' OR client_ip = $2)`, since, clientIP).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("signups: contar: %w", err)
	}
	return n, nil
}

// SetTelegramMessage guarda o id da mensagem enviada ao grupo, usada depois
// para editar a mensagem com a decisão.
func (s *SignupStore) SetTelegramMessage(ctx context.Context, id string, messageID int64) error {
	_, err := s.pool.Exec(ctx, `UPDATE signup_requests SET telegram_message_id = $2 WHERE id = $1`, id, messageID)
	if err != nil {
		return fmt.Errorf("signups: gravar mensagem do telegram: %w", err)
	}
	return nil
}

// ListUnsent devolve pedidos em aberto, criados antes de before, cujo envio
// ao Telegram falhou, dos mais antigos para os mais novos. before deixa de
// fora os que o handler ainda pode estar enviando.
func (s *SignupStore) ListUnsent(ctx context.Context, before time.Time, limit int) ([]SignupRequest, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+signupColumns+` FROM signup_requests
		WHERE telegram_message_id IS NULL AND status = 'pending' AND created_at < $1
		ORDER BY created_at LIMIT $2`, before, limit)
	if err != nil {
		return nil, fmt.Errorf("signups: listar sem mensagem: %w", err)
	}
	defer rows.Close()
	var out []SignupRequest
	for rows.Next() {
		req, err := scanSignup(rows)
		if err != nil {
			return nil, fmt.Errorf("signups: scan: %w", err)
		}
		out = append(out, req)
	}
	return out, rows.Err()
}

// ClaimApproval passa o pedido para approving, em nome de decidedBy, se ele
// estiver pendente (ou preso em approving há mais de alguns minutos).
// ErrNotFound quando o pedido não existe ou já foi decidido: quem chama
// relê com Get para contar o que aconteceu. Um clique só avança; dois
// cliques simultâneos em Aprovar não criam o usuário duas vezes.
func (s *SignupStore) ClaimApproval(ctx context.Context, id, decidedBy string) (SignupRequest, error) {
	return s.claim(ctx, id, decidedBy, SignupPending)
}

// ClaimResend é ClaimApproval para o botão Reenviar do modo convite: pega o
// pedido convidado ou com o convite vencido.
func (s *SignupStore) ClaimResend(ctx context.Context, id, decidedBy string) (SignupRequest, error) {
	return s.claim(ctx, id, decidedBy, SignupInvited, SignupExpired)
}

func (s *SignupStore) claim(ctx context.Context, id, decidedBy string, from ...string) (SignupRequest, error) {
	query := `
		UPDATE signup_requests
		SET status = 'approving', decided_by = $2, updated_at = now(), ` + fmt.Sprintf(markInterrupted, "$5") + `
		WHERE id = $1 AND (status = ANY($4) OR (status = 'approving' AND updated_at < now() - $3::interval))
		RETURNING ` + signupColumns
	req, err := scanSignup(s.pool.QueryRow(ctx, query, id, decidedBy, fmt.Sprintf("%d seconds", int(signupApprovalStale.Seconds())), from, SignupInterrupted))
	if err != nil && !errors.Is(err, ErrNotFound) {
		return SignupRequest{}, fmt.Errorf("signups: reservar aprovação: %w", err)
	}
	return req, err
}

// transition aplica set ao pedido cur, se ele ainda estiver como foi lido: o
// mesmo status e o mesmo convite (uuid e validade). Sem essa amarra, quem leu
// o pedido antes de um Reenviar decidiria sobre o convite novo achando que é
// o velho. cond é uma condição a mais ("" para nenhuma); args são os
// parâmetros de set e cond, a partir de $5. ErrNotFound quando o pedido
// mudou (ou não existe): quem chama relê com Get.
func (s *SignupStore) transition(ctx context.Context, what string, cur SignupRequest, set, cond string, args ...any) (SignupRequest, error) {
	query := `UPDATE signup_requests SET ` + set + `
		WHERE id = $1 AND status = $2
			AND invitation_uuid IS NOT DISTINCT FROM $3::uuid
			AND invitation_expires_at IS NOT DISTINCT FROM $4::timestamptz`
	if cond != "" {
		query += ` AND (` + cond + `)`
	}
	query += ` RETURNING ` + signupColumns
	params := append([]any{cur.ID, cur.Status, cur.InvitationUUID, cur.InvitationExpiresAt}, args...)
	req, err := scanSignup(s.pool.QueryRow(ctx, query, params...))
	if err != nil && !errors.Is(err, ErrNotFound) {
		return SignupRequest{}, fmt.Errorf("signups: %s: %w", what, err)
	}
	return req, err
}

// watchInvitation é o trecho de SET que registra até quando acompanhar um
// link que já podia estar aberto (parâmetro $5; nulo não muda nada). Um link
// novo a acompanhar vale um aviso novo.
const watchInvitation = `invitation_watch_until = GREATEST(invitation_watch_until, $5::timestamptz),
	invitation_alerted_at = CASE WHEN $5::timestamptz IS NULL THEN invitation_alerted_at END`

// ReleaseApproval devolve a pendente um pedido cuja aprovação falhou,
// guardando o motivo, para alguém clicar de novo ou reprovar.
func (s *SignupStore) ReleaseApproval(ctx context.Context, cur SignupRequest, failure string) error {
	_, err := s.transition(ctx, "liberar aprovação", cur,
		`status = 'pending', decided_by = NULL, failure = $5, updated_at = now()`,
		`status = 'approving'`, failure)
	return err
}

// ClaimDecision reserva (approving) o pedido cur para reprovar ou cancelar,
// como ClaimApproval faz para aprovar: enquanto o convite é apagado no
// Authentik, um Reenviar não cria outro nem o notificador mexe no pedido.
// decided_by não muda, porque o pedido pode acabar concluído em nome de quem
// aprovou. Quem reserva precisa terminar com Reject, ReopenInvited,
// FinishApproval ou RestoreDecision.
func (s *SignupStore) ClaimDecision(ctx context.Context, cur SignupRequest) (SignupRequest, error) {
	return s.transition(ctx, "reservar decisão", cur, `status = 'approving', updated_at = now(), `+fmt.Sprintf(markInterrupted, "$6"),
		`status IN ('pending', 'invited', 'expired') OR (status = 'approving' AND updated_at < now() - $5::interval)`,
		fmt.Sprintf("%d seconds", int(signupApprovalStale.Seconds())), SignupInterrupted)
}

// RestoreDecision desfaz ClaimDecision, devolvendo o pedido ao status em que
// estava.
func (s *SignupStore) RestoreDecision(ctx context.Context, cur SignupRequest, status string) error {
	_, err := s.transition(ctx, "desfazer reserva", cur, `status = $5, updated_at = now()`, `status = 'approving'`, status)
	return err
}

// FinishApproval marca o pedido como aprovado, com o usuário do Authentik
// criado ou, se linkedExisting, o que já existia e só entrou no grupo.
// warning guarda o que não saiu como esperado sem desfazer a aprovação (ex.
// o e-mail de senha falhou), ou nil. No modo convite também conclui o pedido
// invited ou expired, quando o notificador acha a conta criada pelo convite
// (quem abriu o link antes do prazo pode terminar depois dele).
func (s *SignupStore) FinishApproval(ctx context.Context, cur SignupRequest, authentikUserPK int64, authentikUsername string, linkedExisting bool, warning *string) (SignupRequest, error) {
	return s.transition(ctx, "concluir aprovação", cur,
		`status = 'approved', authentik_user_pk = $5, authentik_username = $6, linked_existing = $7,
			failure = $8, decided_at = now(), updated_at = now()`,
		`status IN ('approving', 'invited', 'expired')`,
		authentikUserPK, authentikUsername, linkedExisting, warning)
}

// Reject reprova o pedido cur: pendente que nunca teve convite, ou reservado
// por ClaimDecision, com o convite já apagado. watchUntil é até quando
// acompanhar o link que já podia estar aberto (nil se não estava). Se cur já
// tinha o aviso da conta, quem reprovou decidiu sabendo dela, e o aviso fica
// como dado mesmo que o notificador o solte no meio (o Telegram falhou); por
// isso a hora é nova, para ReleaseLateAlert não a reconhecer.
func (s *SignupStore) Reject(ctx context.Context, cur SignupRequest, decidedBy string, watchUntil *time.Time) (SignupRequest, error) {
	return s.transition(ctx, "reprovar", cur,
		`status = 'rejected', decided_by = $6, decided_at = now(), updated_at = now(),
			invitation_watch_until = GREATEST(invitation_watch_until, $5::timestamptz),
			invitation_alerted_at = CASE
				WHEN $5::timestamptz IS NOT NULL THEN NULL
				WHEN $7::boolean THEN now()
				ELSE invitation_alerted_at END`,
		`status IN ('pending', 'approving')`, watchUntil, decidedBy, cur.InvitationAlertedAt != nil)
}

// newInvitation é o trecho de SET que zera o aviso de conta já dado: ele era
// do link anterior, que deixa de ser acompanhado, e o convite novo pode
// precisar de outro.
const newInvitation = `invitation_alerted_at = NULL,
	invitation_watch_until = CASE WHEN invitation_alerted_at IS NULL THEN invitation_watch_until END`

// BeginInvitation registra, antes de pedir o convite ao Authentik, que o
// pedido em approving vai ter um, com a validade expiresAt. Se a resposta se
// perder, é o que diz que pode haver um convite a apagar. watchUntil é o
// link do convite anterior a acompanhar, se houver.
func (s *SignupStore) BeginInvitation(ctx context.Context, cur SignupRequest, expiresAt time.Time, watchUntil *time.Time) (SignupRequest, error) {
	return s.transition(ctx, "registrar convite a criar", cur,
		`invitation_uuid = NULL, invitation_expires_at = $6, updated_at = now(), invitation_alerted_at = NULL,
			invitation_watch_until = GREATEST(
				CASE WHEN invitation_alerted_at IS NULL THEN invitation_watch_until END, $5::timestamptz)`,
		`status = 'approving'`, watchUntil, expiresAt)
}

// ForgetInvitation tira do pedido em approving o convite que acabou de ser
// apagado no Authentik, antes de criar outro.
func (s *SignupStore) ForgetInvitation(ctx context.Context, cur SignupRequest, watchUntil *time.Time) (SignupRequest, error) {
	return s.transition(ctx, "esquecer convite", cur,
		`invitation_uuid = NULL, invitation_expires_at = NULL, updated_at = now(), `+watchInvitation,
		`status = 'approving'`, watchUntil)
}

// MarkInvited registra o convite criado para o pedido em approving.
func (s *SignupStore) MarkInvited(ctx context.Context, cur SignupRequest, invitationUUID string, expiresAt time.Time) (SignupRequest, error) {
	return s.transition(ctx, "marcar convidado", cur,
		`status = 'invited', invitation_uuid = $5::uuid, invitation_expires_at = $6, failure = NULL,
			decided_at = now(), updated_at = now(), `+newInvitation,
		`status = 'approving'`, invitationUUID, expiresAt)
}

// MarkExpired marca o pedido convidado cujo convite, o que está em cur,
// venceu sem a conta ser criada.
func (s *SignupStore) MarkExpired(ctx context.Context, cur SignupRequest) (SignupRequest, error) {
	return s.transition(ctx, "marcar vencido", cur, `status = 'expired', updated_at = now()`, `status = 'invited'`)
}

// ReopenInvited devolve a pendente, com o motivo em failure, um pedido
// reservado por ClaimDecision: o convite foi cancelado ou não tem mais como
// dar certo (ex. o nome de usuário foi tomado). Quem decide clica de novo em
// Aprovar ou reprova. O convite já tem de ter sido apagado; watchUntil é como
// em Reject.
func (s *SignupStore) ReopenInvited(ctx context.Context, cur SignupRequest, failure string, watchUntil *time.Time) (SignupRequest, error) {
	return s.transition(ctx, "reabrir convidado", cur,
		`status = 'pending', decided_by = NULL, decided_at = NULL, failure = $6,
			invitation_uuid = NULL, invitation_expires_at = NULL, updated_at = now(), `+watchInvitation,
		`status = 'approving'`, watchUntil, failure)
}

// ListStuck devolve os pedidos presos em approving há mais de
// signupApprovalStale: o processo caiu, ou o banco falhou, no meio de uma
// decisão.
func (s *SignupStore) ListStuck(ctx context.Context, limit int) ([]SignupRequest, error) {
	return s.list(ctx, "listar presos", `WHERE status = 'approving' AND updated_at < now() - $1::interval
		ORDER BY updated_at LIMIT $2`, fmt.Sprintf("%d seconds", int(signupApprovalStale.Seconds())), limit)
}

// ReleaseStuck devolve a pendente, com o motivo em failure, o pedido cur de
// ListStuck. O convite, se houver, continua registrado, porque pode estar
// vivo. ErrNotFound se alguém já retomou a decisão.
func (s *SignupStore) ReleaseStuck(ctx context.Context, cur SignupRequest, failure string) (SignupRequest, error) {
	return s.transition(ctx, "soltar preso", cur,
		`status = 'pending', decided_by = NULL, decided_at = NULL, failure = $5, updated_at = now()`,
		`status = 'approving' AND updated_at < now() - $6::interval`,
		failure, fmt.Sprintf("%d seconds", int(signupApprovalStale.Seconds())))
}

// ClaimLateAlert reserva o aviso de que a conta de um pedido reprovado ou
// pendente apareceu. ErrNotFound se ele já foi dado ou o pedido mudou.
func (s *SignupStore) ClaimLateAlert(ctx context.Context, cur SignupRequest) (SignupRequest, error) {
	return s.transition(ctx, "reservar aviso de conta", cur, `invitation_alerted_at = now()`,
		`invitation_alerted_at IS NULL AND (
			(status IN ('pending', 'rejected') AND invitation_watch_until IS NOT NULL)
			OR (status = 'pending' AND invitation_expires_at IS NOT NULL))`)
}

// ReleaseLateAlert desfaz ClaimLateAlert quando o Telegram não recebeu o
// aviso, para o notificador tentar de novo. Só confere se a reserva ainda é a
// de cur: um clique no meio pode ter mudado o status do pedido.
func (s *SignupStore) ReleaseLateAlert(ctx context.Context, cur SignupRequest) error {
	_, err := s.pool.Exec(ctx, `UPDATE signup_requests SET invitation_alerted_at = NULL
		WHERE id = $1 AND invitation_alerted_at = $2`, cur.ID, cur.InvitationAlertedAt)
	if err != nil {
		return fmt.Errorf("signups: liberar aviso de conta: %w", err)
	}
	return nil
}

// ListFollowed devolve os pedidos cuja conta o notificador procura no
// Authentik, em now: os convidados, os vencidos com validade depois de
// expiredSince, e, enquanto o aviso não foi dado, os cancelados ou reprovados
// com o link possivelmente aberto e os pendentes que ainda podem ter um
// convite vivo (validade gravada, também depois de expiredSince). Os conferidos há mais tempo (MarkChecked) vêm primeiro,
// para o limite não deixar ninguém sempre de fora.
func (s *SignupStore) ListFollowed(ctx context.Context, now, expiredSince time.Time, limit int) ([]SignupRequest, error) {
	return s.list(ctx, "listar acompanhados", `WHERE status = 'invited'
			OR (status = 'expired' AND invitation_expires_at > $2)
			OR (status IN ('pending', 'rejected') AND invitation_watch_until > $1 AND invitation_alerted_at IS NULL)
			OR (status = 'pending' AND invitation_expires_at > $2 AND invitation_alerted_at IS NULL)
		ORDER BY invitation_checked_at NULLS FIRST, updated_at LIMIT $3`, now, expiredSince, limit)
}

// list devolve os pedidos que where (com a ordem e o limite) escolhe.
func (s *SignupStore) list(ctx context.Context, what, where string, args ...any) ([]SignupRequest, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+signupColumns+` FROM signup_requests `+where, args...)
	if err != nil {
		return nil, fmt.Errorf("signups: %s: %w", what, err)
	}
	defer rows.Close()
	var out []SignupRequest
	for rows.Next() {
		req, err := scanSignup(rows)
		if err != nil {
			return nil, fmt.Errorf("signups: scan: %w", err)
		}
		out = append(out, req)
	}
	return out, rows.Err()
}

// MarkChecked registra que o notificador conferiu o pedido id agora. Não
// mexe em updated_at, que conta o tempo das reservas.
func (s *SignupStore) MarkChecked(ctx context.Context, id string) error {
	_, err := s.pool.Exec(ctx, `UPDATE signup_requests SET invitation_checked_at = now() WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("signups: marcar conferido: %w", err)
	}
	return nil
}
