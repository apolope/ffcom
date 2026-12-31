// Package authentik cria contas na instância central de Authentik pela API
// de administração (/api/v3), usada na aprovação dos pedidos de cadastro:
// cria o usuário sem senha, põe no grupo do FFCom e pede ao Authentik o
// e-mail de recuperação, que é por onde a pessoa escolhe a senha. O token é
// de uma conta de serviço com permissão só para isso. Ver
// docs/architecture.md, "Decisão: cadastro com aprovação pelo Telegram".
// O idioma do e-mail sai do Accept-Language da chamada (ver
// SendRecoveryEmail). No modo convite (SIGNUP_MODE=invite) o FFCom não cria
// o usuário: cria um convite para o flow de cadastro
// (CreateInvitation), e o próprio Authentik manda o e-mail e cria a conta.
package authentik

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ErrUserExists é devolvido quando já há no Authentik um usuário com o nome
// de usuário ou o e-mail pedidos, criado por outro caminho.
var ErrUserExists = errors.New("authentik: usuário já existe")

// Client fala com a API do Authentik. O zero value não serve: use New.
type Client struct {
	baseURL string
	token   string
	http    *http.Client
}

// New devolve um Client para a instância em baseURL (ex.
// https://authentik.abs.a3sitsolutions.com.br), autenticado por token.
func New(baseURL, token string) *Client {
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/") + "/api/v3",
		token:   token,
		http:    &http.Client{Timeout: 20 * time.Second},
	}
}

// User é o recorte do usuário do Authentik que o FFCom usa.
type User struct {
	PK         int64          `json:"pk"`
	Username   string         `json:"username"`
	Email      string         `json:"email"`
	IsActive   bool           `json:"is_active"`
	Type       string         `json:"type"`
	Groups     []string       `json:"groups"`
	Attributes map[string]any `json:"attributes"`
}

// IsServiceAccount diz se a conta é de serviço (token de API, outpost),
// que não é de pessoa e não deve ganhar acesso ao FFCom.
func (u User) IsServiceAccount() bool {
	return u.Type == "service_account" || u.Type == "internal_service_account"
}

// InGroup diz se o usuário já está no grupo groupUUID.
func (u User) InGroup(groupUUID string) bool {
	for _, g := range u.Groups {
		if g == groupUUID {
			return true
		}
	}
	return false
}

// NewUser são os dados de um usuário a criar.
type NewUser struct {
	Username string
	// Name é o nome exibido do Authentik (claim name), que o FFCom mostra
	// em todo lugar; no cadastro vai o apelido escolhido.
	Name       string
	Email      string
	Attributes map[string]any
}

// FindUsername procura o usuário com o nome de usuário username sem
// diferenciar maiúsculas. O Authentik só barra nome repetido idêntico
// (unicidade do Django), então uma conta "Joao" criada pela UI conviveria
// com um "joao" novo, e as duas se confundiriam no FFCom. Devolve nil sem
// erro se não houver.
func (c *Client) FindUsername(ctx context.Context, username string) (*User, error) {
	users, err := c.search(ctx, username)
	if err != nil {
		return nil, err
	}
	for _, u := range users {
		if strings.EqualFold(u.Username, username) {
			return &u, nil
		}
	}
	return nil, nil
}

// FindByEmail devolve todos os usuários com o e-mail email, sem
// diferenciar maiúsculas. No Authentik o e-mail não é único: a mesma pessoa
// pode ter mais de uma conta.
func (c *Client) FindByEmail(ctx context.Context, email string) ([]User, error) {
	users, err := c.search(ctx, email)
	if err != nil {
		return nil, err
	}
	var out []User
	for _, u := range users {
		if strings.EqualFold(u.Email, email) {
			out = append(out, u)
		}
	}
	return out, nil
}

// search usa a busca livre da lista de usuários, que ignora maiúsculas
// (os filtros por campo, como ?username=, são exatos). Ela também casa
// trechos de nome e atributos, então quem chama filtra o resultado.
func (c *Client) search(ctx context.Context, term string) ([]User, error) {
	var page struct {
		Results []User `json:"results"`
	}
	q := url.Values{"search": {term}, "page_size": {"100"}}
	// O termo pode ser o e-mail da pessoa, então fica fora das mensagens de
	// erro, que vão para log.
	if err := c.doLabeled(ctx, http.MethodGet, "/core/users/?"+q.Encode(), "/core/users/?search=<termo>", nil, &page, ""); err != nil {
		return nil, err
	}
	return page.Results, nil
}

// GroupUUID devolve o id do grupo name.
func (c *Client) GroupUUID(ctx context.Context, name string) (string, error) {
	var page struct {
		Results []struct {
			PK   string `json:"pk"`
			Name string `json:"name"`
		} `json:"results"`
	}
	if err := c.do(ctx, http.MethodGet, "/core/groups/?"+url.Values{"name": {name}}.Encode(), nil, &page); err != nil {
		return "", err
	}
	for _, g := range page.Results {
		if g.Name == name {
			return g.PK, nil
		}
	}
	return "", fmt.Errorf("authentik: grupo %q não encontrado", name)
}

// CreateUser cria um usuário ativo, sem senha, no path "users".
func (c *Client) CreateUser(ctx context.Context, n NewUser) (User, error) {
	body := map[string]any{
		"username":   n.Username,
		"name":       n.Name,
		"email":      n.Email,
		"is_active":  true,
		"path":       "users",
		"attributes": n.Attributes,
	}
	var u User
	if err := c.do(ctx, http.MethodPost, "/core/users/", body, &u); err != nil {
		return User{}, err
	}
	return u, nil
}

// AddToGroup põe o usuário no grupo (repetir não é erro).
func (c *Client) AddToGroup(ctx context.Context, groupUUID string, userPK int64) error {
	return c.do(ctx, http.MethodPost, "/core/groups/"+url.PathEscape(groupUUID)+"/add_user/", map[string]any{"pk": userPK}, nil)
}

// SendRecoveryEmail pede ao Authentik o e-mail com o link de definir senha,
// pelo stage de e-mail emailStage, com o link valendo tokenDuration
// (formato do Authentik, ex. "days=3"; vazio usa o padrão do stage), no
// idioma language (pt-BR ou en; vazio usa pt-BR).
//
// O idioma vai no Accept-Language desta chamada, não no settings.locale do
// usuário: o Authentik traduz o e-mail com o idioma ativo na requisição, e o
// LocaleMiddleware dele sempre fixa um (cookie, Accept-Language ou en-us),
// então User.locale() nunca chega a ler settings.locale numa chamada HTTP.
// Ver docs/architecture.md, "Decisão: internacionalização".
func (c *Client) SendRecoveryEmail(ctx context.Context, userPK int64, emailStage, tokenDuration, language string) error {
	body := map[string]any{"email_stage": emailStage}
	if tokenDuration != "" {
		body["token_duration"] = tokenDuration
	}
	if language == "" {
		language = DefaultLanguage
	}
	return c.doLang(ctx, http.MethodPost, fmt.Sprintf("/core/users/%d/recovery_email/", userPK), body, nil, language)
}

// DefaultLanguage é o idioma dos e-mails quando não há um escolhido.
const DefaultLanguage = "pt-BR"

// ErrNotFound é devolvido quando a API responde 404.
var ErrNotFound = errors.New("authentik: não encontrado")

// ErrForbidden é devolvido quando a API responde 403.
var ErrForbidden = errors.New("authentik: sem permissão (403)")

// ErrBadRequest é devolvido quando a API responde 400.
var ErrBadRequest = errors.New("authentik: pedido recusado (400)")

// InvitationNamePrefix é o começo obrigatório do nome dos convites do FFCom.
const InvitationNamePrefix = "ffcom-signup-"

// MaxInvitationValidity é a validade máxima de um convite.
const MaxInvitationValidity = 7 * 24 * time.Hour

// Invitation é o recorte do convite (stage de convite) que o FFCom usa. PK
// é o token do link do convite: não deve ir para log.
type Invitation struct {
	PK      string     `json:"pk"`
	Name    string     `json:"name"`
	Expires *time.Time `json:"expires"`
}

// NewInvitation são os dados de um convite do flow de cadastro. O contrato
// é estrito: fixed_data
// só com email, name, username e attributes, e attributes só com
// ffcom_signup_request e settings.locale.
type NewInvitation struct {
	// Name precisa começar com InvitationNamePrefix.
	Name string
	// Flow é o pk (uuid) do flow do convite, não o slug.
	Flow    string
	Expires time.Time
	// Email, Username e SignupRequest são obrigatórios.
	Email    string
	Username string
	// DisplayName é o name do usuário criado (o apelido).
	DisplayName   string
	SignupRequest string
	// Locale vai em attributes.settings.locale e escolhe o idioma do e-mail
	// do convite (vazio: pt-BR).
	Locale string
}

// FixedData monta o fixed_data do convite no formato do contrato.
func (n NewInvitation) FixedData() map[string]any {
	attrs := map[string]any{"ffcom_signup_request": n.SignupRequest}
	if n.Locale != "" {
		attrs["settings"] = map[string]any{"locale": n.Locale}
	}
	data := map[string]any{
		"email":      n.Email,
		"username":   n.Username,
		"attributes": attrs,
	}
	if n.DisplayName != "" {
		data["name"] = n.DisplayName
	}
	return data
}

// CreateInvitation cria um convite de uso único. O e-mail com o link sai do
// próprio Authentik; não chame o send_email da
// API, ou a pessoa recebe dois.
func (c *Client) CreateInvitation(ctx context.Context, n NewInvitation) (Invitation, error) {
	if !strings.HasPrefix(n.Name, InvitationNamePrefix) {
		return Invitation{}, fmt.Errorf("authentik: nome de convite sem o prefixo %s", InvitationNamePrefix)
	}
	body := map[string]any{
		"name":       n.Name,
		"flow":       n.Flow,
		"single_use": true,
		"expires":    n.Expires.UTC().Format(time.RFC3339),
		"fixed_data": n.FixedData(),
	}
	var inv Invitation
	if err := c.doLabeled(ctx, http.MethodPost, "/stages/invitation/invitations/", "/stages/invitation/invitations/", body, &inv, ""); err != nil {
		return Invitation{}, err
	}
	if inv.PK == "" {
		return Invitation{}, errors.New("authentik: convite criado sem pk na resposta")
	}
	return inv, nil
}

// FindInvitationByName devolve o convite válido chamado name, ou nil sem
// erro se não houver. O Authentik deixa os vencidos fora da lista.
func (c *Client) FindInvitationByName(ctx context.Context, name string) (*Invitation, error) {
	var page struct {
		Results []Invitation `json:"results"`
	}
	q := url.Values{"name": {name}, "page_size": {"100"}}
	if err := c.do(ctx, http.MethodGet, "/stages/invitation/invitations/?"+q.Encode(), nil, &page); err != nil {
		return nil, err
	}
	for _, inv := range page.Results {
		if inv.Name == name {
			return &inv, nil
		}
	}
	return nil, nil
}

// DeleteInvitation apaga o convite pk, chamado name, e diz em deleted se ele
// ainda existia. Convite que não existe mais (usado, vencido ou já apagado)
// não é erro, mas deleted falso importa a quem chama: o de uso único some
// quando a pessoa abre o link, e daí em diante ela ainda pode criar a conta.
// O pk fica fora da mensagem de erro, porque é o token do link.
//
// O DELETE de um convite que já sumiu (o de uso único some quando a pessoa
// abre o link) pode dar 403 em vez de 404. No
// 403, a lista confere: se o convite pk não está mais lá, ele já foi
// apagado; se está, o 403 é de verdade e volta como erro.
func (c *Client) DeleteInvitation(ctx context.Context, pk, name string) (deleted bool, err error) {
	err = c.doLabeled(ctx, http.MethodDelete, "/stages/invitation/invitations/"+url.PathEscape(pk)+"/", "/stages/invitation/invitations/<pk>/", nil, nil, "")
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if !errors.Is(err, ErrForbidden) {
		return err == nil, err
	}
	existing, findErr := c.FindInvitationByName(ctx, name)
	if findErr != nil {
		return false, fmt.Errorf("%w (e a conferência na lista falhou: %v)", err, findErr)
	}
	if existing == nil || existing.PK != pk {
		// Fica registrado porque não é a resposta comum. O nome só leva o id
		// do pedido.
		log.Printf("authentik: apagar convite %s: 403 e fora da lista; tratado como já inexistente", name)
		return false, nil
	}
	return false, err
}

func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	return c.doLang(ctx, method, path, body, out, "")
}

// doLang é do com Accept-Language: language (vazio não manda o header).
func (c *Client) doLang(ctx context.Context, method, path string, body, out any, language string) error {
	return c.doLabeled(ctx, method, path, path, body, out, language)
}

// doLabeled é doLang com label no lugar de path nas mensagens de erro, para
// caminhos que levam segredo (o pk do convite) ou dado pessoal (o e-mail da
// busca).
func (c *Client) doLabeled(ctx context.Context, method, path, label string, body, out any, language string) error {
	var reader io.Reader
	if body != nil {
		payload, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	if language != "" {
		req.Header.Set("Accept-Language", language)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		// O url.Error do net/http repete a URL inteira; a causa dentro dele
		// (timeout, conexão recusada) não.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return fmt.Errorf("authentik: %s %s: falha de rede: %w", method, label, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		detail := strings.TrimSpace(string(raw))
		if len(detail) > 300 {
			detail = detail[:300]
		}
		if method == http.MethodPost && path == "/core/users/" && resp.StatusCode == http.StatusBadRequest && strings.Contains(detail, "username") {
			return fmt.Errorf("%w: %s", ErrUserExists, detail)
		}
		if resp.StatusCode == http.StatusNotFound {
			return fmt.Errorf("%w: %s %s", ErrNotFound, method, label)
		}
		if resp.StatusCode == http.StatusForbidden {
			return fmt.Errorf("%w: %s %s: %s", ErrForbidden, method, label, detail)
		}
		if resp.StatusCode == http.StatusBadRequest {
			return fmt.Errorf("%w: %s %s: %s", ErrBadRequest, method, label, detail)
		}
		return fmt.Errorf("authentik: %s %s: %d %s", method, label, resp.StatusCode, detail)
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("authentik: %s %s: resposta fora do formato: %w", method, label, err)
		}
	}
	return nil
}
