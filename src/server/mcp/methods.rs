//! The JSON-RPC methods: `initialize`, `ping`, `tools/list` and `tools/call`. Any other method
//! is -32601. Bad params to one of these is -32602; bad arguments to a tool are not, see `tools`.

use serde::Deserialize;
use serde_json::{Value, json};

use super::super::auth::Caller;
use super::super::state::AppState;
use super::jsonrpc::{METHOD_NOT_FOUND, RpcError};
use super::tools::{self, ParseError, TOOLS};
use super::{INSTRUCTIONS, SERVER_NAME, resources, results, version};

pub const INITIALIZE: &str = "initialize";

/// Answers one request. Only `tools/call` and `resources/read` touch the database.
pub async fn answer(
    state: &AppState,
    caller: &Caller,
    method: &str,
    params: Option<Value>,
) -> Result<Value, RpcError> {
    match method {
        INITIALIZE => initialize(params, caller.gate_approval),
        "ping" => Ok(json!({})),
        "tools/list" => list_tools(params, caller.gate_approval),
        "tools/call" => call_tool(state, caller, params).await,
        _ if caller.gate_approval => Err(RpcError::new(
            METHOD_NOT_FOUND,
            "A gate approval key can only use the gate tool.",
        )),
        "resources/list" => Ok(resources::list()),
        "resources/templates/list" => Ok(resources::templates_list()),
        "resources/read" => resources::read(state, caller, params).await,
        "resources/subscribe" => resources::subscribe(params, "resources/subscribe"),
        "resources/unsubscribe" => resources::subscribe(params, "resources/unsubscribe"),
        "prompts/list" => Ok(resources::prompts_list()),
        "prompts/get" => resources::prompts_get(params),
        other => Err(RpcError::new(
            METHOD_NOT_FOUND,
            format!(
                "This server has no method \"{other}\"; it answers initialize, ping, tools/list, \
                 tools/call, resources/list, resources/templates/list, resources/read, \
                 resources/subscribe, resources/unsubscribe, prompts/list and prompts/get."
            ),
        )),
    }
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct InitializeParams {
    protocol_version: String,
}

fn initialize(params: Option<Value>, gate_approval: bool) -> Result<Value, RpcError> {
    let params: InitializeParams = parse_params(
        params,
        "initialize needs params with a \
        protocolVersion string, such as {\"protocolVersion\": \"2025-11-25\"}",
    )?;
    let mut capabilities = json!({ "tools": { "listChanged": false } });
    let instructions = if gate_approval {
        "This credential can only use the gate tool to review and decide partner gate items."
    } else {
        capabilities["resources"] = json!({ "subscribe": true, "listChanged": false });
        capabilities["prompts"] = json!({ "listChanged": false });
        INSTRUCTIONS
    };
    Ok(json!({
        "protocolVersion": version::negotiate(&params.protocol_version),
        "capabilities": capabilities,
        "serverInfo": { "name": SERVER_NAME, "version": env!("CARGO_PKG_VERSION") },
        "instructions": instructions,
    }))
}

/// All fifteen tools fit in one page, so a `cursor` is never needed and is ignored.
fn list_tools(params: Option<Value>, gate_approval: bool) -> Result<Value, RpcError> {
    if let Some(params) = params
        && !params.is_object()
    {
        return Err(RpcError::invalid_params(
            "tools/list takes an object as params.",
        ));
    }
    let tools: Vec<Value> = TOOLS
        .iter()
        .filter(|tool| !gate_approval || tool.name == "gate")
        .map(tools::Tool::to_json)
        .collect();
    Ok(json!({ "tools": tools }))
}

#[derive(Deserialize)]
struct CallParams {
    name: String,
    #[serde(default)]
    arguments: Option<Value>,
}

/// What `tools/call` asks for, checked: a known tool and arguments that are an object.
pub fn read_call(params: Option<Value>) -> Result<Result<tools::Call, String>, RpcError> {
    let params: CallParams = parse_params(
        params,
        "tools/call needs params such as {\"name\": \"who\", \"arguments\": {}}",
    )?;
    let arguments = match params.arguments {
        None | Some(Value::Null) => json!({}),
        Some(args @ Value::Object(_)) => args,
        Some(_) => {
            return Err(RpcError::invalid_params(
                "The arguments of tools/call must be a JSON object.",
            ));
        }
    };
    match tools::parse(&params.name, arguments) {
        Ok(call) => Ok(Ok(call)),
        Err(ParseError::Arguments(message)) => Ok(Err(message)),
        Err(ParseError::UnknownTool) => Err(RpcError::invalid_params(format!(
            "There is no tool named \"{}\"; the tools are {}.",
            params.name,
            TOOLS.iter().map(|t| t.name).collect::<Vec<_>>().join(", ")
        ))),
    }
}

async fn call_tool(
    state: &AppState,
    caller: &Caller,
    params: Option<Value>,
) -> Result<Value, RpcError> {
    Ok(match read_call(params)? {
        Ok(call) => tools::call(state, caller, call).await,
        Err(message) => results::argument_failure(&message),
    })
}

/// Params as `T`; anything else is -32602 with serde's words and a hint. Only an object will do:
/// serde would also fill a struct from an array, by position.
fn parse_params<T: serde::de::DeserializeOwned>(
    params: Option<Value>,
    hint: &str,
) -> Result<T, RpcError> {
    let params = params.unwrap_or_else(|| json!({}));
    if !params.is_object() {
        return Err(RpcError::invalid_params(format!(
            "{hint} (params must be an object)."
        )));
    }
    serde_json::from_value(params)
        .map_err(|err| RpcError::invalid_params(format!("{hint} ({err}).")))
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::server::mcp::jsonrpc::INVALID_PARAMS;

    #[test]
    fn initialize_answers_with_a_version_tools_and_instructions() {
        let got = initialize(
            Some(json!({
                "protocolVersion": "2025-06-18",
                "capabilities": {},
                "clientInfo": { "name": "claude-code", "version": "2" },
            })),
            false,
        )
        .unwrap();
        assert_eq!(got["protocolVersion"], json!("2025-06-18"));
        assert_eq!(
            got["capabilities"],
            json!({
                "tools": { "listChanged": false },
                "resources": { "subscribe": true, "listChanged": false },
                "prompts": { "listChanged": false },
            })
        );
        assert_eq!(got["serverInfo"]["name"], json!("myllra"));
        assert_eq!(
            got["serverInfo"]["version"],
            json!(env!("CARGO_PKG_VERSION"))
        );
        assert_eq!(got["instructions"], json!(INSTRUCTIONS));
    }

    #[test]
    fn initialize_offers_the_newest_version_to_a_client_it_does_not_know() {
        let got = initialize(Some(json!({ "protocolVersion": "2030-01-01" })), false).unwrap();
        assert_eq!(got["protocolVersion"], json!("2025-11-25"));
    }

    #[test]
    fn initialize_needs_a_protocol_version() {
        for params in [
            None,
            Some(json!({})),
            Some(json!({ "protocolVersion": 2025 })),
            Some(json!(["2025-06-18"])),
        ] {
            let err = initialize(params, false).unwrap_err();
            assert_eq!(err.code, INVALID_PARAMS);
            assert!(err.message.contains("protocolVersion"));
        }
    }

    #[test]
    fn tools_list_lists_the_fifteen_tools() {
        let got = list_tools(None, false).unwrap();
        let names: Vec<&str> = got["tools"]
            .as_array()
            .unwrap()
            .iter()
            .map(|t| t["name"].as_str().unwrap())
            .collect();
        assert_eq!(
            names,
            [
                "who",
                "post",
                "read",
                "wait",
                "claim",
                "release",
                "done",
                "follow",
                "channel",
                "skill",
                "route",
                "agent",
                "gate",
                "lease",
                "person_agents"
            ]
        );
        for tool in got["tools"].as_array().unwrap() {
            assert!(tool["description"].as_str().is_some_and(|d| !d.is_empty()));
            assert_eq!(tool["inputSchema"]["type"], json!("object"));
            assert!(tool["annotations"].is_object());
        }
        assert!(list_tools(Some(json!({ "cursor": "x" })), false).is_ok());
        assert_eq!(
            list_tools(Some(json!([])), false).unwrap_err().code,
            INVALID_PARAMS
        );
    }

    #[test]
    fn tools_call_needs_a_known_tool_and_object_arguments() {
        assert_eq!(read_call(None).unwrap_err().code, INVALID_PARAMS);
        assert_eq!(
            read_call(Some(json!({ "arguments": {} })))
                .unwrap_err()
                .code,
            INVALID_PARAMS
        );
        assert_eq!(
            read_call(Some(json!({ "name": 5 }))).unwrap_err().code,
            INVALID_PARAMS
        );
        assert_eq!(
            read_call(Some(json!(["who", {}]))).unwrap_err().code,
            INVALID_PARAMS
        );
        let err = read_call(Some(json!({ "name": "shout", "arguments": {} }))).unwrap_err();
        assert_eq!(err.code, INVALID_PARAMS);
        assert!(err.message.contains("\"shout\""));
        assert!(
            err.message
                .contains("who, post, read, wait, claim, release, done, follow, channel, skill")
        );
        let err = read_call(Some(json!({ "name": "who", "arguments": "{}" }))).unwrap_err();
        assert_eq!(err.code, INVALID_PARAMS);
    }

    #[test]
    fn tools_call_takes_missing_or_null_arguments_as_none() {
        assert_eq!(
            read_call(Some(json!({ "name": "who" }))).unwrap(),
            Ok(tools::Call::Who {
                query: Default::default()
            })
        );
        assert_eq!(
            read_call(Some(json!({ "name": "who", "arguments": null }))).unwrap(),
            Ok(tools::Call::Who {
                query: Default::default()
            })
        );
        // Fields beside name and arguments, such as _meta, are fine.
        assert_eq!(
            read_call(Some(json!({ "name": "who", "arguments": {}, "_meta": {} }))).unwrap(),
            Ok(tools::Call::Who {
                query: Default::default()
            })
        );
    }

    #[test]
    fn bad_tool_arguments_are_not_a_json_rpc_error() {
        let got = read_call(Some(
            json!({ "name": "post", "arguments": { "channel": "own" } }),
        ));
        let message = got.unwrap().unwrap_err();
        assert!(message.contains("missing field `text`"), "{message}");
    }
}
