package store

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/jackc/pgx/v5"

	"a3sitsolutions.com/ffcom/server-central/migrations"
)

// newTestDatabase cria um banco vazio só para o teste, no Postgres de
// FFCOM_TEST_DATABASE_URL, e o apaga no fim. Os outros pacotes usam o banco
// da URL ao mesmo tempo, então desfazer migration nele os quebraria.
func newTestDatabase(t *testing.T) string {
	t.Helper()
	base := os.Getenv("FFCOM_TEST_DATABASE_URL")
	if base == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("FFCOM_TEST_DATABASE_URL não definida no CI")
		}
		t.Skip("FFCOM_TEST_DATABASE_URL não definida")
	}
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("ffcom_signups_%d", time.Now().UnixNano())
	admin := func(sql string) error {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		conn, err := pgx.Connect(ctx, base)
		if err != nil {
			return err
		}
		defer conn.Close(ctx)
		_, err = conn.Exec(ctx, sql)
		return err
	}
	if err := admin("CREATE DATABASE " + name); err != nil {
		t.Fatalf("criar banco do teste: %v", err)
	}
	t.Cleanup(func() {
		if err := admin("DROP DATABASE " + name + " WITH (FORCE)"); err != nil {
			t.Errorf("apagar banco do teste: %v", err)
		}
	})
	u.Path = "/" + name
	return u.String()
}

// migrateUpTo faz o boot de uma imagem cujas migrations param em last.
func migrateUpTo(t *testing.T, databaseURL, last string) error {
	t.Helper()
	files := fstest.MapFS{}
	entries, err := fs.ReadDir(migrations.FS, ".")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name()[:4] > last {
			continue
		}
		data, err := fs.ReadFile(migrations.FS, entry.Name())
		if err != nil {
			t.Fatal(err)
		}
		files[entry.Name()] = &fstest.MapFile{Data: data}
	}
	source, err := iofs.New(files, ".")
	if err != nil {
		t.Fatal(err)
	}
	m, err := migrate.NewWithSourceInstance("iofs", source, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if err := m.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		return err
	}
	return nil
}

func newTestSignup(name string) NewSignup {
	return NewSignup{FullName: "Maria da Silva", Username: name, Email: name + "@exemplo.com", Nickname: "Mari", Reason: "Um amigo me chamou"}
}

// inviteTestSignup deixa um pedido novo convidado, com o convite uuid.
func inviteTestSignup(t *testing.T, s *SignupStore, name, uuid string, expires time.Time) SignupRequest {
	t.Helper()
	req, err := s.Create(t.Context(), newTestSignup(name))
	if err != nil {
		t.Fatal(err)
	}
	if req, err = s.ClaimApproval(t.Context(), req.ID, "@apolonio"); err != nil {
		t.Fatal(err)
	}
	if req, err = s.MarkInvited(t.Context(), req, uuid, expires); err != nil {
		t.Fatal(err)
	}
	return req
}

const (
	testInviteA = "00000000-0000-4000-8000-00000000000a"
	testInviteB = "00000000-0000-4000-8000-00000000000b"
)

// A volta de imagem de docs/architecture.md ("Modo convite", "Volta de
// imagem"): com a 0017 aplicada a imagem anterior não sobe; com o down à mão
// e schema_migrations em 16, sobe com os pedidos decidíveis, e a imagem nova
// sobe de novo depois.
func TestSignupInviteMigrationRollback(t *testing.T) {
	dbURL := newTestDatabase(t)
	db, err := Open(t.Context(), dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx, s := t.Context(), db.Signups

	expires := time.Now().Add(24 * time.Hour)
	invited := inviteTestSignup(t, s, "ana", testInviteA, expires)
	expired := inviteTestSignup(t, s, "bia", testInviteB, expires)
	if expired, err = s.MarkExpired(ctx, expired); err != nil {
		t.Fatal(err)
	}
	create := func(name string) SignupRequest {
		t.Helper()
		req, err := s.Create(ctx, newTestSignup(name))
		if err != nil {
			t.Fatal(err)
		}
		return req
	}
	// Resposta perdida: em approving, com validade e sem uuid.
	lost := create("caio")
	if lost, err = s.ClaimApproval(ctx, lost.ID, "@apolonio"); err != nil {
		t.Fatal(err)
	}
	if lost, err = s.BeginInvitation(ctx, lost, expires, nil); err != nil {
		t.Fatal(err)
	}
	pending, rejected := create("davi"), create("eva")
	if _, err = s.Reject(ctx, rejected, "@apolonio", nil); err != nil {
		t.Fatal(err)
	}

	if err := migrateUpTo(t, dbURL, "0016"); err == nil {
		t.Fatal("a imagem anterior subiu com a 0017 aplicada; a volta documentada não seria necessária")
	}

	down, err := fs.ReadFile(migrations.FS, "0017_signup_invite.down.sql")
	if err != nil {
		t.Fatal(err)
	}
	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	// Como o psql --single-transaction do passo a passo.
	script := "BEGIN;\n" + string(down) + "\nUPDATE schema_migrations SET version = 16, dirty = false;\nCOMMIT;"
	if _, err := conn.PgConn().Exec(ctx, script).ReadAll(); err != nil {
		t.Fatalf("0017 down: %v", err)
	}
	if err := migrateUpTo(t, dbURL, "0016"); err != nil {
		t.Fatalf("a imagem anterior não subiu depois da volta: %v", err)
	}

	check := func(when string) {
		t.Helper()
		for _, want := range []struct {
			req    SignupRequest
			status string
			undone bool
		}{{invited, SignupPending, true}, {expired, SignupPending, true}, {lost, SignupPending, true}, {pending, SignupPending, false}, {rejected, SignupRejected, false}} {
			var status, email, failure string
			var decided bool
			if err := conn.QueryRow(ctx, `SELECT status, email, coalesce(failure, ''), decided_by IS NOT NULL FROM signup_requests WHERE id = $1`, want.req.ID).
				Scan(&status, &email, &failure, &decided); err != nil {
				t.Fatal(err)
			}
			if status != want.status || email != want.req.Email || strings.Contains(failure, "apague o convite") != want.undone || decided != (want.status == SignupRejected) {
				t.Errorf("%s, pedido %s: status %s, failure %q, decidido %v", when, want.req.Username, status, failure, decided)
			}
		}
	}
	check("depois do down")
	// As regras da 0016 valem de novo: sem os status novos, um pedido em
	// aberto por e-mail.
	if _, err := conn.Exec(ctx, `UPDATE signup_requests SET status = 'invited' WHERE id = $1`, invited.ID); err == nil {
		t.Error("o status invited ainda é aceito depois do down")
	}
	if _, err := conn.Exec(ctx, `INSERT INTO signup_requests (full_name, username, email, nickname, reason)
		SELECT full_name, 'outra', email, nickname, reason FROM signup_requests WHERE id = $1`, invited.ID); err == nil {
		t.Error("dois pedidos em aberto com o mesmo e-mail depois do down")
	}

	if err := migrateUp(dbURL); err != nil {
		t.Fatalf("novo up: %v", err)
	}
	check("depois do novo up")
	if req, err := s.Get(ctx, invited.ID); err != nil || req.HadInvitation() {
		t.Fatalf("pedido depois do novo up: %+v %v", req, err)
	}
	if req, err := s.ClaimApproval(ctx, invited.ID, "@apolonio"); err != nil {
		t.Fatalf("aprovar depois do novo up: %v", err)
	} else if _, err := s.MarkInvited(ctx, req, testInviteB, expires); err != nil {
		t.Fatalf("convidar depois do novo up: %v", err)
	}
}

// Quem leu o pedido com um convite não decide sobre outro, mesmo que o status
// seja o mesmo.
func TestSignupTransitionsBoundToInvitation(t *testing.T) {
	db, err := Open(t.Context(), newTestDatabase(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx, s := t.Context(), db.Signups
	expires := time.Now().Add(24 * time.Hour)

	old := inviteTestSignup(t, s, "ana", testInviteA, expires)
	req, err := s.ClaimResend(ctx, old.ID, "@apolonio")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimDecision(ctx, old); !errors.Is(err, ErrNotFound) {
		t.Fatalf("reserva dupla: %v", err)
	}
	if req, err = s.ForgetInvitation(ctx, req, nil); err != nil {
		t.Fatal(err)
	}
	if req, err = s.BeginInvitation(ctx, req, expires, nil); err != nil {
		t.Fatal(err)
	}
	current, err := s.MarkInvited(ctx, req, testInviteB, expires)
	if err != nil {
		t.Fatal(err)
	}
	// Mesmo status e mesma validade: só o uuid diferencia.
	if _, err := s.MarkExpired(ctx, old); !errors.Is(err, ErrNotFound) {
		t.Fatalf("vencer pelo convite velho: %v", err)
	}
	if _, err := s.ClaimDecision(ctx, old); !errors.Is(err, ErrNotFound) {
		t.Fatalf("decidir pelo convite velho: %v", err)
	}
	if _, err := s.FinishApproval(ctx, old, 1, "ana", false, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("concluir pelo convite velho: %v", err)
	}
	otherValidity := current
	later := expires.Add(time.Hour)
	otherValidity.InvitationExpiresAt = &later
	if _, err := s.MarkExpired(ctx, otherValidity); !errors.Is(err, ErrNotFound) {
		t.Fatalf("vencer com outra validade: %v", err)
	}
	if _, err := s.MarkExpired(ctx, current); err != nil {
		t.Fatalf("vencer o convite atual: %v", err)
	}
}

// Com mais convidados do que o limite, todos são conferidos em voltas
// seguidas.
func TestSignupListFollowedRotates(t *testing.T) {
	db, err := Open(t.Context(), newTestDatabase(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx, s := t.Context(), db.Signups
	now := time.Now()
	for i := range 5 {
		inviteTestSignup(t, s, fmt.Sprintf("ana%d", i), fmt.Sprintf("00000000-0000-4000-8000-%012d", i), now.Add(time.Hour))
	}
	seen := map[string]int{}
	for range 5 {
		page, err := s.ListFollowed(ctx, now, now, 2)
		if err != nil || len(page) != 2 {
			t.Fatalf("listar: %d %v", len(page), err)
		}
		for _, req := range page {
			seen[req.Username]++
			if err := s.MarkChecked(ctx, req.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	if len(seen) != 5 {
		t.Fatalf("convidados sem conferência: %v", seen)
	}
	for name, n := range seen {
		if n != 2 {
			t.Errorf("%s conferido %d vezes em 5 voltas de 2, esperava 2", name, n)
		}
	}
}
