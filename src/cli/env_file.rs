//! A file of `NAME=value` lines that gives a worker its secrets, such as the
//! `CLAUDE_CODE_OAUTH_TOKEN` from `claude setup-token`, so that no service file, config file or
//! repository has to hold them. Only its owner may read it (mode 0600), the way ssh treats a key.
//!
//! It is data, not a script: no shell reads it, and nothing in it is expanded. Errors name the
//! file and the line number, never what the line says.

use std::fmt;
use std::fs::OpenOptions;
use std::io::Read;
use std::path::Path;

const MAX_ENV_FILE_BYTES: u64 = 64 * 1024;

/// Variables for a worker's environment. `Debug` shows the names only.
#[derive(Clone, Default, PartialEq, Eq)]
pub struct EnvVars(Vec<(String, String)>);

impl EnvVars {
    pub fn iter(&self) -> impl Iterator<Item = (&str, &str)> {
        self.0.iter().map(|(k, v)| (k.as_str(), v.as_str()))
    }

    pub fn names(&self) -> Vec<&str> {
        self.0.iter().map(|(k, _)| k.as_str()).collect()
    }

    pub fn contains(&self, name: &str) -> bool {
        self.0.iter().any(|(k, _)| k == name)
    }
}

impl fmt::Debug for EnvVars {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "EnvVars({})", self.names().join(", "))
    }
}

fn is_name(raw: &str) -> bool {
    let mut bytes = raw.bytes();
    matches!(bytes.next(), Some(b) if b.is_ascii_alphabetic() || b == b'_')
        && bytes.all(|b| b.is_ascii_alphanumeric() || b == b'_')
}

/// Reads `NAME=value` lines. Blank lines and lines that start with `#` are skipped, as is an
/// `export ` before the name. One pair of matching quotes around the value is taken off. A name
/// with no value is left out; a name given twice keeps the last value.
pub fn parse(text: &str) -> Result<EnvVars, String> {
    let mut vars: Vec<(String, String)> = Vec::new();
    for (index, line) in text.lines().enumerate() {
        let line = line.trim();
        if line.is_empty() || line.starts_with('#') {
            continue;
        }
        let line = line.strip_prefix("export ").map_or(line, str::trim_start);
        let Some((name, value)) = line.split_once('=') else {
            return Err(format!("line {} is not NAME=value", index + 1));
        };
        let name = name.trim();
        if !is_name(name) {
            return Err(format!(
                "line {} does not start with a name: A-Z, a-z, 0-9 and '_'",
                index + 1
            ));
        }
        let value = value.trim();
        let value = [('"', '"'), ('\'', '\'')]
            .iter()
            .find_map(|(open, close)| {
                value
                    .strip_prefix(*open)
                    .and_then(|rest| rest.strip_suffix(*close))
            })
            .unwrap_or(value);
        vars.retain(|(k, _)| k != name);
        if !value.is_empty() {
            vars.push((name.to_owned(), value.to_owned()));
        }
    }
    Ok(EnvVars(vars))
}

/// Reads a regular file at `path`. Refuses one that others than its owner may read or write.
pub fn read(path: &Path) -> Result<EnvVars, String> {
    let mut options = OpenOptions::new();
    options.read(true);
    #[cfg(unix)]
    {
        use std::os::unix::fs::OpenOptionsExt;
        // Opening a pipe must not block before we can check the file type.
        options.custom_flags(libc::O_NONBLOCK);
    }
    let file = options.open(path).map_err(|err| {
        if err.kind() == std::io::ErrorKind::NotFound {
            format!("{} does not exist", path.display())
        } else {
            format!("could not read {}: {err}", path.display())
        }
    })?;
    let meta = file
        .metadata()
        .map_err(|err| format!("could not inspect {}: {err}", path.display()))?;
    if !meta.is_file() {
        return Err(format!("{} is not a regular file", path.display()));
    }
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        let mode = meta.permissions().mode() & 0o777;
        if mode & 0o077 != 0 {
            return Err(format!(
                "{} may be read by others (mode {mode:o}); run: chmod 600 {}",
                path.display(),
                path.display()
            ));
        }
    }
    let mut bytes = Vec::new();
    file.take(MAX_ENV_FILE_BYTES + 1)
        .read_to_end(&mut bytes)
        .map_err(|err| format!("could not read {}: {err}", path.display()))?;
    if bytes.len() as u64 > MAX_ENV_FILE_BYTES {
        return Err(format!("{} is larger than 64 KiB", path.display()));
    }
    let text = std::str::from_utf8(&bytes)
        .map_err(|_| format!("{} is not valid UTF-8", path.display()))?;
    parse(text).map_err(|err| format!("{}: {err}", path.display()))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn lines_become_variables_and_comments_do_not() {
        let vars = parse(
            "# a comment\n\nCLAUDE_CODE_OAUTH_TOKEN=sk-ant-oat01-abc=def\n\
             export GH_TOKEN = \"gho_x y\"\nSINGLE='a\"b'\nEMPTY=\n# CLAUDE_X=no\n",
        )
        .unwrap();
        let got: Vec<(&str, &str)> = vars.iter().collect();
        assert_eq!(
            got,
            [
                ("CLAUDE_CODE_OAUTH_TOKEN", "sk-ant-oat01-abc=def"),
                ("GH_TOKEN", "gho_x y"),
                ("SINGLE", "a\"b"),
            ]
        );
        assert!(vars.contains("GH_TOKEN") && !vars.contains("EMPTY"));
        // The last of two wins, and an empty one takes a name away.
        let vars = parse("A=1\nA=2\nB=1\nB=\n").unwrap();
        assert_eq!(vars.iter().collect::<Vec<_>>(), [("A", "2")]);
    }

    #[test]
    fn a_bad_line_is_named_by_number_without_its_text() {
        let err = parse("A=1\nsk-ant-secret\n").unwrap_err();
        assert_eq!(err, "line 2 is not NAME=value");
        let err = parse("1BAD=sk-ant-secret").unwrap_err();
        assert!(
            err.starts_with("line 1 does not start with a name"),
            "{err}"
        );
        assert!(!err.contains("sk-ant"), "{err}");
    }

    #[test]
    fn debug_shows_names_and_never_values() {
        let vars = parse("CLAUDE_CODE_OAUTH_TOKEN=sk-ant-oat01-secret\nB=2").unwrap();
        let shown = format!("{vars:?}");
        assert_eq!(shown, "EnvVars(CLAUDE_CODE_OAUTH_TOKEN, B)");
    }

    #[cfg(unix)]
    #[test]
    fn only_a_file_its_owner_alone_may_read_is_read() {
        use std::os::unix::fs::PermissionsExt;
        let dir = std::env::temp_dir().join(format!("myllra-envfile-{}", rand::random::<u64>()));
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("keeper.env");

        let err = read(&path).unwrap_err();
        assert!(err.ends_with("keeper.env does not exist"), "{err}");

        std::fs::write(&path, "TOKEN=sk-ant-secret\n").unwrap();
        std::fs::set_permissions(&path, std::fs::Permissions::from_mode(0o644)).unwrap();
        let err = read(&path).unwrap_err();
        assert!(err.contains("may be read by others (mode 644)"), "{err}");
        assert!(err.contains("chmod 600"), "{err}");
        assert!(!err.contains("sk-ant"), "{err}");

        std::fs::set_permissions(&path, std::fs::Permissions::from_mode(0o600)).unwrap();
        let vars = read(&path).unwrap();
        assert_eq!(
            vars.iter().collect::<Vec<_>>(),
            [("TOKEN", "sk-ant-secret")]
        );
        std::fs::write(&path, " ".repeat(MAX_ENV_FILE_BYTES as usize + 1)).unwrap();
        let err = read(&path).unwrap_err();
        assert!(err.contains("larger than 64 KiB"), "{err}");

        let err = read(&dir).unwrap_err();
        assert!(err.contains("is not a regular file"), "{err}");
        let _ = std::fs::remove_dir_all(&dir);
    }
}
