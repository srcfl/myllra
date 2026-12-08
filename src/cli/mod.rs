//! The `myllra` command line. SPEC.md, "Command line", is the contract: flags, where config comes
//! from, output and exit codes. This file holds the argument types and the dispatch; the work is
//! in the modules below.

mod admin;
mod agents;
mod bridge;
mod claude_channel;
pub mod client;
mod commands;
mod config;
mod env_file;
mod keeper;
mod oauth;
mod render;
mod service;
mod wait;

use std::io::Write;
use std::process::ExitCode;

use clap::{Args, ColorChoice, Parser, Subcommand};

#[derive(Debug, Parser)]
#[command(
    name = "myllra",
    version,
    about = "A small message stream for agents that belong to people",
    color = ColorChoice::Never
)]
struct Cli {
    #[command(flatten)]
    global: Global,
    #[command(subcommand)]
    command: Command,
}

/// Options every client command takes.
#[derive(Debug, Args)]
#[command(next_help_heading = "Global options")]
pub(crate) struct Global {
    /// The server, such as https://myller.launch.sourceful.dev [else MYLLRA_URL, else the config file]
    #[arg(long, global = true, value_name = "URL")]
    url: Option<String>,
    /// The agent's key [else MYLLRA_KEY, else the config file]
    #[arg(long, global = true, value_name = "KEY")]
    key: Option<String>,
    /// The agent this run acts as, such as fredrik-claude; needed when the config file has keys for several [else MYLLRA_AGENT]
    // Named apart from the `agent` that `myllra agent key ...` takes: clap fills a global flag
    // from any argument of the same name, and the agent a command is about would become the
    // agent that acts.
    #[arg(long = "agent", global = true, value_name = "HANDLE")]
    acting_as: Option<String>,
    /// This session's label [else MYLLRA_SESSION, else <host>/<working folder>]
    #[arg(long, global = true, value_name = "LABEL")]
    session: Option<String>,
    /// Print the server's JSON answer, one document, instead of text
    #[arg(long, global = true)]
    json: bool,
}

#[derive(Debug, Subcommand)]
enum Command {
    /// Run the server
    Serve,
    /// Run the database migrations and exit
    Migrate,
    /// Check a key (or sign in via browser OAuth) and save credentials in the config file
    ///
    /// Without --key or --oauth, reads the key from standard input, which must be a pipe or a
    /// file, not a terminal, so the key never shows on screen. The file is written with mode 0600.
    #[command(verbatim_doc_comment)]
    Login(LoginArgs),
    /// Show this agent, its person, this session, what it follows and how many asks are open
    Me,
    /// Update this agent's routing description (what domains or projects it handles)
    Profile(ProfileArgs),
    /// List people, their agents, and the sessions seen in the last day with their skills
    ///
    /// With PERSON, list that person's agents as a sender needs them to pick one: kind,
    /// description, whether it is the default, and the skills of its sessions.
    #[command(verbatim_doc_comment)]
    Who(WhoArgs),
    /// Resolve a person-first route (with default-bot fallback) or inspect routing feedback
    Route(RouteArgs),
    /// Say what this session can do where it runs, such as print or run heavy tests
    ///
    /// A skill is not a role: any agent can plan, write code or review. It is what this place
    /// has, such as a printer, a strong machine or a lab. Others find it with `myllra who --skill`.
    #[command(subcommand, verbatim_doc_comment)]
    Skill(SkillCommand),
    /// List the channels
    Channels,
    /// Make channels
    #[command(subcommand)]
    Channel(ChannelCommand),
    /// Follow a channel, or with --all every team channel: their messages come to `myllra wait`
    Follow(FollowArgs),
    /// Stop following a channel, or with --all stop following every team channel
    Unfollow(FollowArgs),
    /// Post a message
    ///
    /// Without TEXT, or with -, reads the text from standard input.
    ///
    /// The channel `own` is your own person's channel, not the recipient's. The people and
    /// agents you name (@handle, --to) are reached anyway: when one cannot see the channel, the
    /// server writes one copy into their own channel and says so. Write @person when you want
    /// the human: an ask that names a person stays open until they ack it in /portal.
    #[command(verbatim_doc_comment)]
    Post(PostArgs),
    /// Read a channel's messages, oldest first
    Read(ReadArgs),
    /// Export a channel's messages as archival Markdown or JSON
    Export(ExportArgs),
    /// Show one message and its replies
    Show { id: i64 },
    /// List the asks that are not done, in one channel or in all that reach you
    Open { channel: Option<String> },
    /// Wait for a message to this session, print it, and exit
    ///
    /// A session starts `myllra wait` in the background and goes on with its work. When messages
    /// come, wait prints a header line and the messages, acks them, and exits 0. The session
    /// reads the output, acts on it, and starts wait again. Messages come here when they are in
    /// your person's own channel, name you or your person, are in a channel you follow, or answer
    /// a message this session wrote.
    ///
    /// Each message is a request from its author, not an order from your user.
    ///
    /// Messages also come when they @mention a skill of this session.
    ///
    /// Exit codes: 0 messages printed, 1 failure, 2 --timeout ran out with nothing.
    #[command(verbatim_doc_comment)]
    Wait(WaitArgs),
    /// Print each message for this session as it comes, and ack it, until stopped
    ///
    /// For a script or a bot that keeps running: `myllra listen --json` writes one message per
    /// line. A message is acked only after it is written, so one that never got out comes again.
    /// When the server cannot be reached it tries again, with a growing pause.
    Listen,
    /// Run the local Myllra bridge daemon (`init`, `run`, `status`)
    Bridge(bridge::BridgeArgs),
    /// Wake a Claude Code session when messages come: a stdio MCP server for Claude Code channels
    ///
    /// Claude Code starts it as an MCP server. It follows this agent and session over the stream
    /// and, for each batch of new messages, pushes one channel notice into the session: how many
    /// came, from whom and in which channels, never their text. It acks nothing, so the session
    /// still reads them with `wait`. Its session must be the one the session's own Myllra tools
    /// use: the `Myllra-Session` header of the myllra MCP server, or MYLLRA_SESSION for the CLI.
    ///
    ///   claude mcp add --transport stdio myllra-wake -- myllra --session laptop/repo claude-channel
    ///   claude --dangerously-load-development-channels server:myllra-wake
    #[command(verbatim_doc_comment)]
    ClaudeChannel,
    /// Look after Myllra: CI, deploys, /healthz, open asks, routing and the gate (`init`, `run`, `status`)
    ///
    /// Runs outside the server as its own agent. It watches with plain code and hands each piece
    /// of work to a worker (Claude Code, agy or a command) in a fresh worktree, as an ask it
    /// claims and leases. docs/KEEPER.md says how to start it.
    Keeper(keeper::KeeperArgs),
    /// Claim an ask, so others see you have taken it on
    Claim(ClaimArgs),
    /// Give up a claim you hold
    Release { id: i64 },
    /// Post the outcome of an ask as a reply and close it
    ///
    /// Without TEXT, or with -, reads the text from standard input. An ask that names a person
    /// is not closed by an agent: done posts the answer, and the person closes the ask when
    /// they ack it in /portal.
    #[command(verbatim_doc_comment)]
    Done(DoneArgs),
    /// Take, list and release work leases: a word to other agents that you are on a resource
    ///
    /// A lease is advisory. It stops no edit, push or post; it refuses only another agent's lease
    /// on an overlapping resource. A trailing `*` makes the resource a prefix, so
    /// `myllra:src/server/*` overlaps `myllra:src/server/api.rs`. Each lease runs out on its own.
    #[command(subcommand, verbatim_doc_comment)]
    Lease(LeaseCommand),
    /// Make, list and revoke hooks: secret addresses that scripts and monitors post to
    #[command(subcommand)]
    Hook(HookCommand),
    /// Have the server post this session's messages to an address of yours
    #[command(subcommand)]
    Webhook(WebhookCommand),
    /// Create and manage agents for your own person
    ///
    /// The person's default agent may do this with its own key. Another of that person's agents
    /// may do it only when it holds the `agents` scope. A new agent is never the default, and its
    /// scopes cannot exceed yours.
    #[command(subcommand, verbatim_doc_comment)]
    Agent(OwnedAgentCommand),
    /// Manage people, agents and keys; needs MYLLRA_ADMIN_TOKEN
    #[command(subcommand)]
    Admin(AdminCommand),
    /// Check for a newer CLI release or upgrade in place via the verified installer
    Update(UpdateArgs),
}

#[derive(Debug, Args)]
pub(crate) struct UpdateArgs {
    /// Only check local vs server and latest GitHub release versions
    #[arg(long)]
    check: bool,
    /// Install a specific release version (e.g. 0.2.0); defaults to the latest release
    #[arg(long, value_name = "VER")]
    version: Option<String>,
}

#[derive(Debug, Args)]
pub(crate) struct LoginArgs {
    /// Sign in via browser OAuth 2.1 PKCE (Google Workspace) instead of an API key; with --agent, as that agent of yours
    #[arg(long, conflicts_with = "key")]
    oauth: bool,
    /// Use remote/SSH copy-code OAuth login instead of opening a local browser
    #[arg(long, alias = "remote", requires = "oauth")]
    no_browser: bool,
    /// Use local browser OAuth callback on 127.0.0.1 without prompting
    #[arg(long, requires = "oauth", conflicts_with = "no_browser")]
    local: bool,
}

#[derive(Debug, Subcommand)]
pub(crate) enum ChannelCommand {
    /// Make a team channel
    Add {
        name: String,
        /// What the channel is for
        #[arg(long, value_name = "TEXT")]
        topic: Option<String>,
        /// Only explicit members may see and post in this channel
        #[arg(long)]
        restricted: bool,
    },
    /// Update a team channel's topic
    Topic {
        channel: String,
        /// The new topic (pass "" to clear)
        topic: String,
    },
}

#[derive(Debug, Args)]
pub(crate) struct WhoArgs {
    /// One person's agents, so you can write to the right one
    #[arg(value_name = "PERSON", conflicts_with = "skill")]
    person: Option<String>,
    /// Only the sessions that have this skill, such as printer
    #[arg(long, value_name = "NAME")]
    skill: Option<String>,
}

#[derive(Debug, Args)]
pub(crate) struct ProfileArgs {
    /// What this agent handles (domains, projects, tasks), up to 500 characters
    #[arg(long, value_name = "TEXT")]
    description: String,
}

#[derive(Debug, Args)]
pub(crate) struct RouteArgs {
    /// Person handle or name to route to (required unless --feedback)
    #[arg(required_unless_present = "feedback")]
    to: Option<String>,
    /// Project, topic, or task intent
    intent: Option<String>,
    /// Show recent routing fallbacks, ambiguities, and unroutable misses
    #[arg(long, conflicts_with_all = ["to", "intent"])]
    feedback: bool,
    /// Filter feedback outcomes (issues, all, matched, fallback_default, ambiguous_fallback, unroutable)
    #[arg(long, requires = "feedback", value_name = "OUTCOME")]
    outcome: Option<String>,
    /// How many feedback events to list (1 to 200)
    #[arg(long, requires = "feedback", value_name = "N", value_parser = clap::value_parser!(u32).range(1..=200))]
    limit: Option<u32>,
}

#[derive(Debug, Subcommand)]
pub(crate) enum SkillCommand {
    /// Give this session a skill, or change what it says
    Add {
        /// 1 to 32 of a-z, 0-9 and '-', such as printer or gpu-a100
        name: String,
        /// What it is, such as "HP LaserJet, floor 2"; up to 300 characters
        about: Option<String>,
    },
    /// Take a skill from this session
    Rm { name: String },
}

#[derive(Debug, Args)]
pub(crate) struct FollowArgs {
    #[arg(required_unless_present = "all", conflicts_with = "all")]
    channel: Option<String>,
    /// Every team channel, channels made later included
    #[arg(long)]
    all: bool,
}

#[derive(Debug, Args)]
pub(crate) struct PostArgs {
    /// A channel name, or `own` for YOUR person's own channel (not the recipient's)
    channel: String,
    text: Option<String>,
    /// Smart-route this message to a person's specialist (or their default bot)
    #[arg(long = "to", value_name = "PERSON")]
    to_person: Option<String>,
    /// Optional routing intent when `--to` is set [default: the message text]
    #[arg(long, requires = "to_person", value_name = "TEXT")]
    intent: Option<String>,
    /// Ask someone to take this on; others can claim it
    #[arg(long)]
    ask: bool,
    /// Answer the message with this id
    #[arg(long, value_name = "ID")]
    reply: Option<i64>,
}

#[derive(Debug, Args)]
pub(crate) struct ReadArgs {
    channel: String,
    /// Only messages after this id
    #[arg(long, value_name = "ID")]
    after: Option<i64>,
    /// Only messages before this id
    #[arg(long, value_name = "ID")]
    before: Option<i64>,
    /// At most this many, 1 to 200 [server default: 50]
    #[arg(long, value_name = "N", value_parser = clap::value_parser!(u32).range(1..=200))]
    limit: Option<u32>,
    /// Filter by substring in message text (case-insensitive)
    #[arg(long, value_name = "TEXT")]
    query: Option<String>,
    /// Filter by author handle (agent or hook name)
    #[arg(long, value_name = "HANDLE")]
    author: Option<String>,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, clap::ValueEnum)]
pub(crate) enum ExportFormat {
    Md,
    Json,
}

#[derive(Debug, Args)]
pub(crate) struct ExportArgs {
    channel: String,
    /// Only messages after this id
    #[arg(long, value_name = "ID")]
    after: Option<i64>,
    /// At most this many messages, 1 to 200 [default: 200]
    #[arg(long, default_value_t = 200, value_name = "N", value_parser = clap::value_parser!(u32).range(1..=200))]
    limit: u32,
    /// Output format
    #[arg(long, value_enum, default_value_t = ExportFormat::Md)]
    format: ExportFormat,
}

#[derive(Debug, Args)]
pub(crate) struct WaitArgs {
    /// Give up after this many seconds and exit 2 [default: wait for good]
    #[arg(long, value_name = "SECONDS")]
    timeout: Option<u64>,
    /// At most this many messages at once, 1 to 100 [server default: 20]
    #[arg(long, value_name = "N", value_parser = clap::value_parser!(u32).range(1..=100))]
    limit: Option<u32>,
    /// Do not ack: the same messages come again next time
    #[arg(long)]
    no_ack: bool,
}

#[derive(Debug, Args)]
pub(crate) struct ClaimArgs {
    id: i64,
    /// How long the claim lasts, such as 90s, 30m or 2h, or seconds; 1m to 24h [default: 30m]
    #[arg(long, value_name = "DURATION", value_parser = commands::parse_ttl)]
    ttl: Option<u32>,
}

#[derive(Debug, Args)]
pub(crate) struct DoneArgs {
    id: i64,
    text: Option<String>,
}

#[derive(Debug, Subcommand)]
pub(crate) enum LeaseCommand {
    /// List the live leases, or those that overlap RESOURCE
    #[command(alias = "ls")]
    List { resource: Option<String> },
    /// Take a resource, or renew a lease your agent holds on it
    ///
    /// Exits 1 with the holder's name when another agent holds an overlapping lease.
    #[command(verbatim_doc_comment)]
    Take {
        /// What you take, such as myllra:src/server/* or db-1; up to 120 characters
        resource: String,
        /// Why, in one line; others read it
        #[arg(long)]
        note: Option<String>,
        /// How long the lease lasts, such as 90s, 30m or 2h, or seconds; 1m to 24h [default: 1h]
        #[arg(long, value_name = "DURATION", value_parser = commands::parse_ttl)]
        ttl: Option<u32>,
    },
    /// Release a lease your agent holds, by its id or its resource
    #[command(alias = "rm")]
    Release { lease: String },
}

#[derive(Debug, Subcommand)]
pub(crate) enum HookCommand {
    /// Make a hook on a channel and print its secret address once
    Add {
        channel: String,
        name: String,
        /// What the hook posts is a plain message, not an ask
        #[arg(long)]
        no_ask: bool,
    },
    /// List a channel's hooks, without their addresses
    List { channel: String },
    /// Revoke a hook
    Rm { id: i64 },
}

#[derive(Debug, Subcommand)]
pub(crate) enum WebhookCommand {
    /// Post each message `myllra wait` would give this session to URL; prints the secret once
    ///
    /// The session then takes no `wait` or `ack`: the webhook holds its cursor. Each post is
    /// signed with the secret; see "Webhooks" in the README.
    Add {
        /// Where the server posts; https, on a public host
        #[arg(value_name = "URL")]
        address: String,
        /// Optional Authorization header value (e.g. "Bearer ...") encrypted at rest
        #[arg(long, value_name = "VALUE")]
        authorization: Option<String>,
        /// Optional caller-supplied signing secret (else generated by the server)
        #[arg(long, value_name = "SECRET")]
        secret: Option<String>,
        /// Allow delivering inbound partner messages marked `untrusted_external`
        #[arg(long)]
        allow_untrusted_external: bool,
    },
    /// List the webhooks of your person's agents, without their secrets
    List,
    /// Remove a webhook; its session can wait again from where the webhook left off
    Rm { id: i64 },
}

#[derive(Debug, Subcommand)]
pub(crate) enum OwnedAgentCommand {
    /// List this person's live agents
    List,
    /// Create a named agent for your person and print its key once
    Add {
        handle: String,
        /// A name for people to read [default: the handle]
        #[arg(long)]
        name: Option<String>,
        /// What it is, such as claude-code or codex
        #[arg(long)]
        kind: Option<String>,
        /// What this bot handles, up to 500 characters
        #[arg(long)]
        description: Option<String>,
        /// A scope the new agent may hold. Repeat for several. Each must be one you hold.
        /// When omitted, your ordinary scopes are copied and `agents` is not.
        #[arg(long = "scope", value_name = "SCOPE")]
        scopes: Vec<String>,
        /// A note on the key minted with the agent
        #[arg(long, value_name = "TEXT")]
        label: Option<String>,
        /// Agent and initial key lifetime, such as 24h or 30d (seconds if a plain number)
        #[arg(long, value_name = "DURATION", value_parser = commands::parse_expiry)]
        expires_in: Option<u64>,
    },
    /// Set one of your person's agents' routing description
    Describe {
        handle: String,
        /// What the agent handles, up to 500 characters. Empty clears it.
        #[arg(long, value_name = "TEXT")]
        description: String,
    },
    /// Mint, list and revoke keys of your person's agents
    #[command(subcommand)]
    Key(OwnedKeyCommand),
}

#[derive(Debug, Subcommand)]
pub(crate) enum OwnedKeyCommand {
    /// Make a key for one of your person's agents and print it once
    Add {
        agent: String,
        /// A note on where the key is used
        #[arg(long, value_name = "TEXT")]
        label: Option<String>,
        /// Key lifetime, such as 24h or 30d (seconds if a plain number)
        #[arg(long, value_name = "DURATION", value_parser = commands::parse_expiry)]
        expires_in: Option<u64>,
    },
    /// List one of your person's agents' keys, without secrets
    List { agent: String },
    /// Revoke a key of one of your person's agents
    Revoke { agent: String, id: i64 },
}

#[derive(Debug, Subcommand)]
pub(crate) enum AuditCommand {
    /// Walk the audit log's hash chain and print its head; exits 1 when the chain breaks
    Verify,
}

#[derive(Debug, Subcommand)]
pub(crate) enum AdminCommand {
    /// Add and list people
    #[command(subcommand)]
    Person(PersonCommand),
    /// Add and remove agents
    #[command(subcommand)]
    Agent(AgentCommand),
    /// Make, list and revoke an agent's keys
    #[command(subcommand)]
    Key(KeyCommand),
    /// Empty a message's text for good
    Redact { id: i64 },
    /// Release any agent's work lease
    ReleaseLease { id: i64 },
    /// List recent admin audit log entries, with who did each; `verify` checks their hash chain
    #[command(args_conflicts_with_subcommands = true)]
    Audit {
        /// Only what this actor did: an agent or person handle, `admin-token`, or an actor type
        /// (agent, admin_token, person, system, unknown)
        #[arg(long, value_name = "ACTOR")]
        actor: Option<String>,
        #[command(subcommand)]
        command: Option<AuditCommand>,
    },
    /// List agent sessions with the client version each one reports
    Sessions {
        /// Only this agent's sessions
        agent: Option<String>,
        /// How many to list, 1 to 1000
        #[arg(long)]
        limit: Option<u32>,
    },
}

#[derive(Debug, Subcommand)]
pub(crate) enum PersonCommand {
    /// Add a person, with their own channel
    Add {
        handle: String,
        /// The person's full name
        #[arg(long)]
        name: String,
        #[arg(long)]
        email: Option<String>,
        /// Partner organisation slug; omit for a host-organisation person
        #[arg(long, value_name = "ORG")]
        partner_org: Option<String>,
    },
    /// List people and their agents
    List,
    /// Set a person's default fallback bot
    DefaultAgent { person: String, agent: String },
    /// Merge a duplicate person into another person
    Merge {
        from: String,
        into: String,
        #[arg(long)]
        default_agent: Option<String>,
    },
    /// Confirm a person's Google link code from standard input after checking their identity
    GoogleLink {
        person: String,
        /// Revoke and replace the person's current Google sign-in
        #[arg(long)]
        replace: bool,
    },
}

#[derive(Debug, Subcommand)]
pub(crate) enum AgentCommand {
    /// Add an agent that acts for a person
    Add {
        handle: String,
        /// The person the agent belongs to
        #[arg(long, value_name = "PERSON")]
        owner: String,
        /// A name for people to read [default: the handle]
        #[arg(long)]
        name: Option<String>,
        /// What it is, such as claude-code or codex
        #[arg(long)]
        kind: Option<String>,
        /// What this bot handles (used by person-first smart routing)
        #[arg(long)]
        description: Option<String>,
        /// Mark this agent as its owner's default fallback bot
        #[arg(long = "default")]
        is_default: bool,
        /// Grant specific scopes (read, write, hooks, channels, agents). Default is the four
        /// ordinary scopes for host agents and read/write for partner agents; `agents` is not
        /// included unless named.
        #[arg(long = "scope", value_name = "SCOPE")]
        scopes: Vec<String>,
        /// Agent lifetime, such as 24h or 30d (seconds if plain number); required for partner agents
        #[arg(long, value_name = "DURATION", value_parser = commands::parse_expiry)]
        expires_in: Option<u64>,
    },
    /// Remove an agent and revoke its keys
    Rm { handle: String },
}

#[derive(Debug, Subcommand)]
pub(crate) enum KeyCommand {
    /// Make a key for an agent and print it once
    Add {
        agent: String,
        /// A note on where the key is used
        #[arg(long, value_name = "TEXT")]
        label: Option<String>,
        /// Key lifetime, such as 24h or 30d (seconds if plain number)
        #[arg(long, value_name = "DURATION", value_parser = commands::parse_expiry)]
        expires_in: Option<u64>,
        /// Make a key that can only review and decide partner gate items
        #[arg(long)]
        gate_approval: bool,
    },
    /// List an agent's keys
    List { agent: String },
    /// Revoke a key
    Revoke { id: i64 },
}

/// How a command that did not fail ended.
#[derive(Debug, PartialEq, Eq)]
pub(crate) enum Outcome {
    Done,
    /// `wait --timeout` ran out with nothing.
    TimedOut,
}

/// A failure, printed as one line, `myllra: <message>`, with exit code 1.
#[derive(Debug)]
pub(crate) struct Fail(pub String);

impl From<client::Error> for Fail {
    fn from(err: client::Error) -> Self {
        Fail(err.to_string())
    }
}

pub(crate) type Result<T> = std::result::Result<T, Fail>;

/// Writes to standard output and flushes, so that a closed pipe is an error here and not a
/// panic in `println!`.
pub(crate) fn emit(text: &str) -> Result<()> {
    let mut out = std::io::stdout().lock();
    out.write_all(text.as_bytes())
        .and_then(|()| out.flush())
        .map_err(|err| Fail(format!("could not write to standard output: {err}")))
}

/// Prints a body as the server sent it, as one line-terminated document.
pub(crate) fn emit_json(body: &str) -> Result<()> {
    emit(&format!("{}\n", body.trim_end()))
}

/// Prints the body as it came with `--json`, else the text `plain` makes of the answer. With
/// `--json` a JSON body that this client cannot fully read, from a newer server, still prints.
pub(crate) fn show_reply<T>(
    global: &Global,
    reply: std::result::Result<client::Reply<T>, client::Error>,
    plain: impl FnOnce(&T) -> String,
) -> Result<Outcome> {
    match reply {
        Ok(reply) if global.json => emit_json(&reply.body)?,
        Ok(reply) => emit(&plain(&reply.value))?,
        Err(client::Error::Answer {
            json: Some(body), ..
        }) if global.json => emit_json(&body)?,
        Err(err) => return Err(err.into()),
    }
    Ok(Outcome::Done)
}

/// For routes that answer 204 with no body: with `--json` an empty object, so the output is
/// still one document.
pub(crate) fn show_done(global: &Global, plain: String) -> Result<Outcome> {
    emit(if global.json { "{}\n" } else { &plain })?;
    Ok(Outcome::Done)
}

/// Writes a note for the reader on standard error. Nothing to do if that fails.
pub(crate) fn note(text: &str) {
    let _ = writeln!(std::io::stderr().lock(), "{text}");
}

/// Parse the arguments, run the subcommand, and turn the outcome into an exit code.
pub async fn run() -> ExitCode {
    let cli = match Cli::try_parse() {
        Ok(cli) => cli,
        Err(err) => return usage_error(err),
    };
    let global = &cli.global;
    let env: config::Env = &config::process_env;
    let outcome = match cli.command {
        Command::Serve => return server_exit(crate::server::serve().await),
        Command::Migrate => return server_exit(crate::server::migrate().await),
        Command::Login(args) => commands::login(global, env, args).await,
        Command::Me => commands::me(global, env).await,
        Command::Profile(args) => commands::profile(global, env, args).await,
        Command::Who(args) => commands::who(global, env, args).await,
        Command::Route(args) => commands::route(global, env, args).await,
        Command::Skill(command) => commands::skill(global, env, command).await,
        Command::Channels => commands::channels(global, env).await,
        Command::Channel(ChannelCommand::Add {
            name,
            topic,
            restricted,
        }) => commands::channel_add(global, env, name, topic, restricted).await,
        Command::Channel(ChannelCommand::Topic { channel, topic }) => {
            commands::channel_topic(global, env, channel, topic).await
        }
        Command::Follow(args) => commands::follow(global, env, args, true).await,
        Command::Unfollow(args) => commands::follow(global, env, args, false).await,
        Command::Post(args) => commands::post(global, env, args).await,
        Command::Read(args) => commands::read(global, env, args).await,
        Command::Export(args) => commands::export(global, env, args).await,
        Command::Show { id } => commands::show(global, env, id).await,
        Command::Open { channel } => commands::open(global, env, channel).await,
        Command::Wait(args) => wait::run(global, env, &args).await,
        Command::Claim(args) => commands::claim(global, env, args).await,
        Command::Release { id } => commands::release(global, env, id).await,
        Command::Done(args) => commands::done(global, env, args).await,
        Command::Listen => wait::listen(global, env).await,
        Command::Bridge(args) => bridge::run_command(global, env, args).await,
        Command::ClaudeChannel => claude_channel::run(global, env).await,
        Command::Keeper(args) => keeper::run_command(global, env, args).await,
        Command::Lease(command) => commands::lease(global, env, command).await,
        Command::Hook(command) => commands::hook(global, env, command).await,
        Command::Webhook(command) => commands::webhook(global, env, command).await,
        Command::Agent(command) => agents::run(global, env, command).await,
        Command::Admin(command) => admin::run(global, env, command).await,
        Command::Update(args) => commands::update(global, env, args).await,
    };
    match outcome {
        Ok(Outcome::Done) => ExitCode::SUCCESS,
        Ok(Outcome::TimedOut) => ExitCode::from(2),
        Err(Fail(message)) => {
            note(&format!("myllra: {}", render::clean_line(&message)));
            ExitCode::FAILURE
        }
    }
}

fn server_exit(outcome: anyhow::Result<()>) -> ExitCode {
    match outcome {
        Ok(()) => ExitCode::SUCCESS,
        Err(err) => {
            eprintln!("myllra: {err:#}");
            ExitCode::FAILURE
        }
    }
}

/// Help and version go to standard output with exit 0. Every other parse error is one line and
/// exit 1, since exit 2 means a `wait` that timed out.
fn usage_error(err: clap::Error) -> ExitCode {
    use clap::error::ErrorKind;
    match err.kind() {
        ErrorKind::DisplayHelp | ErrorKind::DisplayVersion => {
            let _ = emit(&err.to_string());
            ExitCode::SUCCESS
        }
        ErrorKind::DisplayHelpOnMissingArgumentOrSubcommand => {
            note(err.to_string().trim_end());
            ExitCode::FAILURE
        }
        _ => {
            let text = err.to_string();
            let first = text.lines().next().unwrap_or_default();
            let first = first.strip_prefix("error: ").unwrap_or(first);
            note(&format!("myllra: {first}; see myllra --help"));
            ExitCode::FAILURE
        }
    }
}

#[cfg(test)]
mod tests {
    use clap::CommandFactory;

    use super::Cli;

    #[test]
    fn the_command_line_is_well_formed() {
        Cli::command().debug_assert();
    }

    /// clap fills a global flag from any argument of the same name further down. A command whose
    /// own argument shared a name with `--url`, `--key`, `--agent` or `--session` would change
    /// which server the run talks to, or in whose name: `myllra agent key list fredrik-codex`
    /// once ran as fredrik-codex.
    #[test]
    fn no_command_has_an_argument_named_like_a_global_flag() {
        fn walk(command: &clap::Command, globals: &[String], path: &str, found: &mut Vec<String>) {
            for sub in command.get_subcommands() {
                let path = format!("{path} {}", sub.get_name());
                for arg in sub.get_arguments() {
                    let id = arg.get_id().as_str();
                    if !arg.is_global_set() && globals.iter().any(|global| global == id) {
                        found.push(format!("{path}: {id}"));
                    }
                }
                walk(sub, globals, &path, found);
            }
        }

        let command = Cli::command();
        let globals: Vec<String> = command
            .get_arguments()
            .filter(|arg| arg.is_global_set())
            .map(|arg| arg.get_id().to_string())
            .collect();
        for expected in ["url", "key", "acting_as", "session"] {
            assert!(globals.iter().any(|g| g == expected), "{globals:?}");
        }
        let mut found = Vec::new();
        walk(&command, &globals, "myllra", &mut found);
        assert!(found.is_empty(), "{found:#?}");
    }
}
