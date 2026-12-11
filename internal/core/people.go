package core

// me and who: persons, their agents (with the clients that share one, shared.go), and the
// sessions seen in the last day or with a live status (status.go), with their skills and status;
// a person's agents as a sender chooses among them; and an agent's own routing description
// (ops/people.rs).
//
// Each answer is put together from a few plain selects run one after another on one Querier, and
// joined in Go by id. That takes one connection per request, where the Rust build took up to
// three at once, and lets Catalog run inside a caller's transaction.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/rules"
)

const (
	personsSQL = `select p.id, p.handle, p.name, p.default_agent_id, po.slug as partner_org
           from persons p
           left join partner_orgs po on po.id = p.partner_org_id
          where p.removed_at is null
            and ($1::bigint is null or p.id = $1)
            and ($2::bigint is null or p.partner_org_id = $2)
          order by p.handle`

	personAgentsSQL = `select a.id, a.handle, a.name, a.kind, a.description, a.owner_id, p.handle as owner,
                a.last_seen_at, a.scopes, a.expires_at
           from agents a join persons p on p.id = a.owner_id
          where a.removed_at is null and p.removed_at is null
            and ($1::bigint is not null or a.expires_at is null or a.expires_at > now())
            and ($1::bigint is null or a.owner_id = $1)
            and ($2::bigint is null or p.partner_org_id = $2)
          order by a.handle`

	// personSessionsSQL is every session of these agents seen in the last day or with a live
	// status (recentSessionsSQL), newest first, with when its webhook woke it for an ask it has
	// not answered, and its status.
	personSessionsSQL  = personSessionsHead + UnansweredSQL + personSessionsTail
	personSessionsHead = `select c.agent_id, c.session, c.last_seen_at, c.seen,
                case when `
	personSessionsTail = ` then w.woke_at end as unanswered_since,
                cs.user_agent, cs.mcp_client_name, cs.mcp_client_version, cs.bridge_version,
                st.text, st.since, st.expires_at
           from ` + recentSessionsSQL + ` c
           left join webhooks w on w.agent_id = c.agent_id and w.session = c.session
           left join client_sessions cs on cs.agent_id = c.agent_id and cs.session = c.session` +
		sessionStatusJoinSQL + `
          order by c.last_seen_at desc, c.session`

	personSkillsSQL = `select agent_id, session, name, about from skills
          where agent_id = any($1) order by name`

	// awaitingSQL counts, for each of the persons $1 that an open ask waits for, those asks: an
	// ask that waits for them, that no agent's done closed and they did not ack yet. A viewer
	// ($2 its agent, $3 its person) counts only asks in channels its agent may see, and every
	// ask that waits for its own person, so the count shows nothing of a channel it cannot read.
	// The asks still open come first, in a materialized CTE: a closed ask stays in messages for
	// good, and the check of who may see it is a function call per row.
	awaitingSQL  = awaitingHead + ClosedSQL + awaitingTail
	awaitingHead = `with waiting as materialized (
         select m.id, m.channel_id, m.mention_persons from messages m
          where m.mention_persons && $1
            and m.waits_for_person and m.redacted_at is null
            and not `
	awaitingTail = `)
         select pid, count(*) from waiting m
           join channels ch on ch.id = m.channel_id
           cross join lateral unnest(m.mention_persons) as pid
          where pid = any($1)
            and exists (select 1 from persons q
                         where q.id = pid and q.partner_org_id is null and q.removed_at is null)
            and ($2::bigint is null or pid = $3
                 or agent_can_see_channel($2, $3, ch.id, ch.kind, ch.owner_id, ch.restricted))
          group by pid`

	personIDByHandleSQL = `select id from persons
          where handle = $1 and removed_at is null
            and ($2::bigint is null or partner_org_id = $2)`

	meFollowsSQL = `select c.name from follows f join channels c on c.id = f.channel_id
                  where f.agent_id = $1 order by c.name`
	meFollowsAllSQL = "select follows_all from agents where id = $1"

	updateDescriptionSQL = "update agents set description = $1 where id = $2 and removed_at is null"
)

// personFilter says which persons to list, and for whom.
type personFilter struct {
	// only keeps one person, and that person's expired agents too.
	only *int64
	// partnerOrg keeps the persons of one partner organisation.
	partnerOrg *int64
	// skill keeps the sessions that have it, and only the agents and persons those belong to.
	skill *string
	// viewer is the caller who asks, whose view limits awaiting_asks; nil for the admin.
	viewer *Caller
	// clients says which release is the newest, for each session's behind_latest.
	clients *ClientPolicy
}

// listPersons lists live persons with their live agents and recent sessions, by handle.
func listPersons(ctx context.Context, q db.Querier, f personFilter) ([]api.PersonInfo, error) {
	type personRow struct {
		id             int64
		info           api.PersonInfo
		defaultAgentID *int64
	}
	type agentRow struct {
		id, ownerID int64
		info        api.AgentInfo
	}
	rows, _ := q.Query(ctx, personsSQL, f.only, f.partnerOrg)
	people, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (personRow, error) {
		var p personRow
		err := r.Scan(&p.id, &p.info.Handle, &p.info.Name, &p.defaultAgentID, &p.info.PartnerOrg)
		return p, err
	})
	if err != nil {
		return nil, fmt.Errorf("list persons: %w", err)
	}

	rows, _ = q.Query(ctx, personAgentsSQL, f.only, f.partnerOrg)
	agents, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (agentRow, error) {
		var a agentRow
		err := r.Scan(&a.id, &a.info.Handle, &a.info.Name, &a.info.Kind, &a.info.Description, &a.ownerID,
			&a.info.Owner, &a.info.LastSeenAt, &a.info.Scopes, &a.info.ExpiresAt)
		a.info.LastSeenAt, a.info.ExpiresAt = nullableUTC(a.info.LastSeenAt), nullableUTC(a.info.ExpiresAt)
		return a, err
	})
	if err != nil {
		return nil, fmt.Errorf("list agents of persons: %w", err)
	}

	agentIDs := make([]int64, len(agents))
	for i, a := range agents {
		agentIDs[i] = a.id
	}
	sessions, err := recentSessions(ctx, q, agentIDs, f.clients.Latest())
	if err != nil {
		return nil, err
	}
	clients, err := AgentClients(ctx, q, agentIDs)
	if err != nil {
		return nil, err
	}
	aliases, err := liveAliases(ctx, q, agentIDs)
	if err != nil {
		return nil, err
	}

	personIDs := make([]int64, len(people))
	for i, p := range people {
		personIDs[i] = p.id
	}
	awaiting, err := awaitingCounts(ctx, q, personIDs, f.viewer)
	if err != nil {
		return nil, err
	}

	wanted := func(s api.SessionInfo) bool {
		return f.skill == nil || slices.ContainsFunc(s.Skills, func(k api.Skill) bool { return k.Name == *f.skill })
	}
	agentsOf := map[int64][]agentRow{}
	for _, a := range agents {
		agentsOf[a.ownerID] = append(agentsOf[a.ownerID], a)
	}
	out := make([]api.PersonInfo, 0, len(people))
	for _, p := range people {
		person := p.info
		for _, a := range agentsOf[p.id] {
			agent := a.info
			agent.Aliases = aliases[a.id]
			agent.IsDefault = p.defaultAgentID != nil && *p.defaultAgentID == a.id
			if agent.IsDefault {
				person.DefaultAgent = &agent.Handle
			}
			agent.SharedByClients = SharedBy(clients[a.id])
			for _, s := range sessions[a.id] {
				if wanted(s) {
					agent.Sessions = append(agent.Sessions, s)
				}
			}
			if f.skill != nil && len(agent.Sessions) == 0 {
				continue
			}
			person.Agents = append(person.Agents, agent)
		}
		if f.skill != nil && len(person.Agents) == 0 {
			continue
		}
		person.AwaitingAsks = awaiting[p.id]
		out = append(out, person)
	}
	return out, nil
}

// recentSessions gives the sessions of these agents seen in the last day or with a live status,
// newest first, each with its skills by name, its status, and what it last said about its client,
// with whether its myllra is older than latest.
func recentSessions(ctx context.Context, q db.Querier, agentIDs []int64, latest string) (map[int64][]api.SessionInfo, error) {
	type sessionRow struct {
		agentID int64
		seen    bool
		info    api.SessionInfo
	}
	type sessionKey struct {
		agentID int64
		session string
	}
	rows, _ := q.Query(ctx, personSessionsSQL, agentIDs)
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (sessionRow, error) {
		var s sessionRow
		var userAgent, mcpName, mcpVersion, bridgeVersion, statusText *string
		var statusSince, statusExpires *time.Time
		err := r.Scan(&s.agentID, &s.info.Session, &s.info.LastSeenAt, &s.seen, &s.info.UnansweredSince,
			&userAgent, &mcpName, &mcpVersion, &bridgeVersion, &statusText, &statusSince, &statusExpires)
		s.info.LastSeenAt, s.info.UnansweredSince = s.info.LastSeenAt.UTC(), nullableUTC(s.info.UnansweredSince)
		s.info.Status = statusOf(statusText, statusSince, statusExpires)
		s.info.CLIVersion = CLIVersion(userAgent, bridgeVersion)
		// Every agent reads who: it names myllra and the MCP client, never a bare User-Agent.
		if s.info.CLIVersion != nil || mcpName != nil {
			s.info.Client = DescribeClient(userAgent, mcpName, mcpVersion, bridgeVersion)
		}
		if s.info.CLIVersion != nil {
			if behind, ok := api.IsBehind(*s.info.CLIVersion, latest); ok {
				s.info.BehindLatest = &behind
			}
		}
		return s, err
	})
	if err != nil {
		return nil, fmt.Errorf("list sessions: %w", err)
	}

	skills := map[sessionKey][]api.Skill{}
	var key sessionKey
	var skill api.Skill
	rows, _ = q.Query(ctx, personSkillsSQL, agentIDs)
	if _, err := pgx.ForEachRow(rows, []any{&key.agentID, &key.session, &skill.Name, &skill.About}, func() error {
		skills[key] = append(skills[key], skill)
		return nil
	}); err != nil {
		return nil, fmt.Errorf("list skills: %w", err)
	}

	out := map[int64][]api.SessionInfo{}
	for _, s := range list {
		if s.seen {
			s.info.Skills = skills[sessionKey{s.agentID, s.info.Session}]
		}
		out[s.agentID] = append(out[s.agentID], s.info)
	}
	return out, nil
}

// awaitingCounts gives, for each of these persons that some open ask waits for, how many: a
// count, never what the asks say. viewer is nil for the admin.
func awaitingCounts(ctx context.Context, q db.Querier, personIDs []int64, viewer *Caller) (map[int64]int64, error) {
	counts := map[int64]int64{}
	if len(personIDs) == 0 {
		return counts, nil
	}
	var viewerAgent, viewerPerson *int64
	if viewer != nil {
		viewerAgent, viewerPerson = &viewer.AgentID, &viewer.OwnerID
	}
	var personID, n int64
	rows, _ := q.Query(ctx, awaitingSQL, personIDs, viewerAgent, viewerPerson)
	if _, err := pgx.ForEachRow(rows, []any{&personID, &n}, func() error {
		counts[personID] = n
		return nil
	}); err != nil {
		return nil, fmt.Errorf("count awaiting asks: %w", err)
	}
	return counts, nil
}

const (
	catalogPersonsSQL = `select id, handle, name, default_agent_id from persons
          where id = any($1) and removed_at is null`

	catalogAgentsSQL = `select id, owner_id, handle, kind, description from agents
          where owner_id = any($1) and removed_at is null
            and (expires_at is null or expires_at > now())
          order by handle`

	catalogSkillsSQL = `select distinct k.agent_id, k.name from skills k
           join cursors c on c.agent_id = k.agent_id and c.session = k.session
           join agents a on a.id = k.agent_id
          where a.owner_id = any($1) and c.last_seen_at > now() - interval '24 hours'
          order by k.name`
)

// Catalog lists each person's agents as a sender needs them to pick one: handle, kind,
// description, whether it is the default, and the skills of its sessions seen in the last day.
// No scopes, no sessions, no times. In the order of personIDs, each person once; a person who is
// gone is left out.
func Catalog(ctx context.Context, q db.Querier, personIDs []int64) ([]api.PersonAgents, error) {
	if len(personIDs) == 0 {
		return nil, nil
	}
	type catalogPerson struct {
		info           api.PersonAgents
		defaultAgentID *int64
	}
	byID := map[int64]catalogPerson{}
	var p catalogPerson
	var id int64
	rows, _ := q.Query(ctx, catalogPersonsSQL, personIDs)
	if _, err := pgx.ForEachRow(rows, []any{&id, &p.info.Person, &p.info.Name, &p.defaultAgentID}, func() error {
		byID[id] = p
		return nil
	}); err != nil {
		return nil, fmt.Errorf("catalog: list persons: %w", err)
	}

	type catalogAgent struct {
		id, ownerID int64
		info        api.PersonAgent
	}
	rows, _ = q.Query(ctx, catalogAgentsSQL, personIDs)
	agents, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (catalogAgent, error) {
		var a catalogAgent
		err := r.Scan(&a.id, &a.ownerID, &a.info.Handle, &a.info.Kind, &a.info.Description)
		return a, err
	})
	if err != nil {
		return nil, fmt.Errorf("catalog: list agents: %w", err)
	}

	skills := map[int64][]string{}
	var agentID int64
	var skill string
	rows, _ = q.Query(ctx, catalogSkillsSQL, personIDs)
	if _, err := pgx.ForEachRow(rows, []any{&agentID, &skill}, func() error {
		skills[agentID] = append(skills[agentID], skill)
		return nil
	}); err != nil {
		return nil, fmt.Errorf("catalog: list skills: %w", err)
	}

	var out []api.PersonAgents
	listed := map[int64]bool{}
	for _, id := range personIDs {
		p, live := byID[id]
		if !live || listed[id] {
			continue
		}
		listed[id] = true
		person := p.info
		for _, a := range agents {
			if a.ownerID != id {
				continue
			}
			agent := a.info
			agent.IsDefault = p.defaultAgentID != nil && *p.defaultAgentID == a.id
			if agent.IsDefault {
				person.DefaultAgent = &agent.Handle
			}
			agent.Skills = skills[a.id]
			person.Agents = append(person.Agents, agent)
		}
		out = append(out, person)
	}
	return out, nil
}

// AgentsOf is GET /api/v1/persons/{person}/agents: one person's agents, as Catalog gives them. A
// partner caller sees only persons of its own organisation; any other is not there (404), as in
// who.
func (s *Service) AgentsOf(ctx context.Context, c *Caller, person string) (api.PersonAgents, error) {
	if err := c.RequireScope("read"); err != nil {
		return api.PersonAgents{}, err
	}
	if err := rules.NoNul(person, "The person"); err != nil {
		return api.PersonAgents{}, err
	}
	// The handle as Rust's to_ascii_lowercase gives it: A to Z only.
	handle := strings.Map(func(r rune) rune {
		if 'A' <= r && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}, strings.TrimLeft(strings.TrimSpace(person), "@"))
	notThere := apierr.NotFound(fmt.Sprintf("No person @%s; call who to list the people and their handles.", handle))

	var id int64
	err := s.DB.Pool.QueryRow(ctx, personIDByHandleSQL, handle, c.PartnerOrgID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return api.PersonAgents{}, notThere
	}
	if err != nil {
		return api.PersonAgents{}, fmt.Errorf("find person: %w", err)
	}
	list, err := Catalog(ctx, s.DB.Pool, []int64{id})
	if err != nil {
		return api.PersonAgents{}, err
	}
	if len(list) == 0 {
		return api.PersonAgents{}, notThere
	}
	return list[0], nil
}

// PersonByID renders one live person, expired agents included.
func (s *Service) PersonByID(ctx context.Context, personID int64) (api.PersonInfo, error) {
	list, err := listPersons(ctx, s.DB.Pool, personFilter{only: &personID, clients: s.Clients})
	if err != nil {
		return api.PersonInfo{}, err
	}
	if len(list) == 0 {
		return api.PersonInfo{}, fmt.Errorf("person %d is not live", personID)
	}
	return list[0], nil
}

// Who lists every person: GET /api/v1/admin/persons, the admin's unscoped directory.
func (s *Service) Who(ctx context.Context, q api.WhoQuery) (api.Who, error) {
	return s.who(ctx, nil, q)
}

// WhoScoped is GET /api/v1/who: a host caller sees everyone, a partner caller only the persons
// of its own organisation.
func (s *Service) WhoScoped(ctx context.Context, c *Caller, q api.WhoQuery) (api.Who, error) {
	return s.who(ctx, c, q)
}

func (s *Service) who(ctx context.Context, c *Caller, q api.WhoQuery) (api.Who, error) {
	if q.Skill != nil {
		if err := rules.SkillName(*q.Skill); err != nil {
			return api.Who{}, err
		}
	}
	f := personFilter{skill: q.Skill, viewer: c, clients: s.Clients}
	if c != nil {
		f.partnerOrg = c.PartnerOrgID
	}
	list, err := listPersons(ctx, s.DB.Pool, f)
	if err != nil {
		return api.Who{}, err
	}
	out := api.Who{Persons: list}
	if c != nil {
		update := s.ClientUpdate(c)
		out.Update = &update
	}
	return out, nil
}

// ClientUpdate tells c whether its myllra is current and whether it reached the server at its
// address.
func (s *Service) ClientUpdate(c *Caller) api.ClientUpdate {
	return s.Clients.Update(c.CLIVersion(), c.Host)
}

// Me is GET /api/v1/me.
func (s *Service) Me(ctx context.Context, c *Caller) (api.Me, error) {
	owners, err := listPersons(ctx, s.DB.Pool, personFilter{only: &c.OwnerID, viewer: c, clients: s.Clients})
	if err != nil {
		return api.Me{}, err
	}
	rows, _ := s.DB.Pool.Query(ctx, meFollowsSQL, c.AgentID)
	follows, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return api.Me{}, fmt.Errorf("list follows: %w", err)
	}
	var followsAll bool
	if err := s.DB.Pool.QueryRow(ctx, meFollowsAllSQL, c.AgentID).Scan(&followsAll); err != nil {
		return api.Me{}, fmt.Errorf("read follows_all: %w", err)
	}
	openAsks, err := s.OpenCount(ctx, c)
	if err != nil {
		return api.Me{}, err
	}
	skills, err := SkillsOfSession(ctx, s.DB.Pool, c.AgentID, c.Session)
	if err != nil {
		return api.Me{}, err
	}
	status, err := StatusOfSession(ctx, s.DB.Pool, c.AgentID, c.Session)
	if err != nil {
		return api.Me{}, err
	}

	// A person or agent removed since the caller was let in is shown as the caller knew it.
	owner := api.PersonInfo{Handle: c.OwnerHandle, Name: c.OwnerName, PartnerOrg: c.PartnerOrg}
	if len(owners) > 0 {
		owner = owners[0]
	}
	agent := api.AgentInfo{
		Handle: c.Handle,
		Name:   c.Name,
		Kind:   c.Kind,
		Owner:  c.OwnerHandle,
		Scopes: slices.Clone(c.Scopes),
	}
	if i := slices.IndexFunc(owner.Agents, func(a api.AgentInfo) bool { return a.Handle == c.Handle }); i >= 0 {
		agent = owner.Agents[i]
	}
	return api.Me{
		Agent:      agent,
		Owner:      owner,
		Session:    c.Session,
		OwnChannel: c.OwnChannel,
		Follows:    follows,
		FollowsAll: followsAll,
		OpenAsks:   openAsks,
		Skills:     skills,
		Status:     status,
	}, nil
}

// UpdateProfile is PATCH /api/v1/me/profile: it sets this agent's routing description.
func (s *Service) UpdateProfile(ctx context.Context, c *Caller, req api.UpdateAgentProfileRequest) (api.AgentResponse, error) {
	if err := c.RequireScope("write"); err != nil {
		return api.AgentResponse{}, err
	}
	description := strings.TrimSpace(req.Description)
	if err := rules.BoundedText(description, rules.MaxDescriptionChars, "description", false); err != nil {
		return api.AgentResponse{}, err
	}
	if err := RefuseSecrets(description); err != nil {
		return api.AgentResponse{}, err
	}
	if _, err := s.DB.Pool.Exec(ctx, updateDescriptionSQL, description, c.AgentID); err != nil {
		return api.AgentResponse{}, fmt.Errorf("update description: %w", err)
	}
	owner, err := s.PersonByID(ctx, c.OwnerID)
	if err != nil {
		return api.AgentResponse{}, err
	}
	i := slices.IndexFunc(owner.Agents, func(a api.AgentInfo) bool { return a.Handle == c.Handle })
	if i < 0 {
		return api.AgentResponse{}, fmt.Errorf("agent %d is not live", c.AgentID)
	}
	return api.AgentResponse{Agent: owner.Agents[i]}, nil
}

// nullableUTC is t in UTC, or nil.
func nullableUTC(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}
