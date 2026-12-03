use lazygram_core::{compile_with_permissions, parse, Bridge, PermissionSet, Program, Vm};
#[cfg(unix)]
use std::os::unix::process::CommandExt;
use std::{
    collections::HashMap,
    env, fs,
    io::{self, BufRead, Read, Write},
    net::SocketAddr,
    path::PathBuf,
    process::{Command, Output, Stdio},
    sync::Arc,
    time::{SystemTime, UNIX_EPOCH},
};
use tokio::sync::Mutex;
use tonic::{transport::Server, Request, Response, Status};

pub mod proto {
    tonic::include_proto!("lazygram.v1");
}

const BLOCK_TIMEOUT: &str = "30s";
const MAX_BRIDGE_PAYLOAD: usize = 4 << 20;
const DEFAULT_MAX_BLOCK_OUTPUT: usize = 1 << 20;

fn block_output_limit() -> usize {
    env::var("LAZYGRAM_NATIVE_MAX_OUTPUT_BYTES")
        .ok()
        .and_then(|value| value.parse().ok())
        .filter(|value| *value > 0)
        .unwrap_or(DEFAULT_MAX_BLOCK_OUTPUT)
}

fn native_process_limit() -> u64 {
    env::var("LAZYGRAM_NATIVE_MAX_PROCESSES")
        .ok()
        .and_then(|value| value.parse().ok())
        .filter(|value| *value > 0)
        .unwrap_or(1024)
}
fn native_file_limit() -> u64 {
    env::var("LAZYGRAM_NATIVE_MAX_FILES")
        .ok()
        .and_then(|value| value.parse().ok())
        .filter(|value| *value > 0)
        .unwrap_or(1024)
}

fn native_memory_limit() -> u64 {
    env::var("LAZYGRAM_NATIVE_MAX_MEMORY_BYTES")
        .ok()
        .and_then(|value| value.parse().ok())
        .filter(|value| *value > 0)
        // Go and some JS runtimes reserve virtual address space well above
        // their resident usage during startup. A 512 MiB RLIMIT_AS causes
        // otherwise small blocks to fail before user code runs. Keep the
        // limit bounded, but leave enough address space for eight language
        // blocks to execute concurrently; hosts can lower/raise it explicitly.
        .unwrap_or(2 * 1024 * 1024 * 1024)
}

struct VmService {
    vm: Arc<Mutex<Vm<ProcessBridge>>>,
}

#[tonic::async_trait]
impl proto::runtime_bridge_server::RuntimeBridge for VmService {
    async fn execute(
        &self,
        request: Request<proto::Envelope>,
    ) -> Result<Response<proto::Envelope>, Status> {
        let envelope = request.into_inner();
        if envelope.payload.len() > MAX_BRIDGE_PAYLOAD {
            return Err(Status::resource_exhausted("route payload exceeds 4 MiB"));
        }
        let mut input = String::from_utf8(envelope.payload)
            .map_err(|_| Status::invalid_argument("route payload must be UTF-8"))?;
        if let Some(event) = envelope.kind.strip_prefix("event:") {
            input = format!("event:{event}:{input}");
        }
        let mut vm = self.vm.lock().await;
        let payload = vm
            .dispatch(&input)
            .map_err(Status::internal)?
            .unwrap_or_default()
            .into_bytes();
        if payload.len() > MAX_BRIDGE_PAYLOAD {
            return Err(Status::resource_exhausted("route response exceeds 4 MiB"));
        }
        Ok(Response::new(proto::Envelope {
            id: 0,
            kind: "route.response".into(),
            payload,
            trace_id: String::new(),
        }))
    }

    async fn telegram(
        &self,
        _request: Request<proto::TelegramRequest>,
    ) -> Result<Response<proto::TelegramResponse>, Status> {
        Err(Status::unimplemented(
            "Telegram calls belong to the Go API layer",
        ))
    }
}

fn arg_value(args: &[String], name: &str) -> Option<String> {
    let equals_prefix = format!("{name}=");
    for index in 1..args.len() {
        if args[index] == name {
            return args.get(index + 1).cloned();
        }
        if let Some(value) = args[index].strip_prefix(&equals_prefix) {
            return Some(value.to_owned());
        }
    }
    None
}

const VALUE_OPTIONS: &[&str] = &[
    "--allow-block",
    "--native-max-output-bytes",
    "--native-max-processes",
    "--listen",
    "--cert",
    "--key",
    "--ca",
];

fn bot_file_arg(args: &[String]) -> Option<&str> {
    let mut index = 1;
    while index < args.len() {
        let arg = &args[index];
        if VALUE_OPTIONS.iter().any(|option| arg == option) {
            index += 2;
        } else if VALUE_OPTIONS
            .iter()
            .any(|option| matches!(arg.strip_prefix(option), Some(value) if value.starts_with('=')))
        {
            index += 1;
        } else if !arg.starts_with('-') {
            return Some(arg);
        } else {
            index += 1;
        }
    }
    None
}

async fn serve_grpc(
    vm: Arc<Mutex<Vm<ProcessBridge>>>,
    args: &[String],
) -> Result<(), Box<dyn std::error::Error + Send + Sync>> {
    let address: SocketAddr = arg_value(args, "--listen")
        .ok_or("--listen is required")?
        .parse()?;
    let cert = fs::read(arg_value(args, "--cert").ok_or("--cert is required")?)?;
    let key = fs::read(arg_value(args, "--key").ok_or("--key is required")?)?;
    let ca = fs::read(arg_value(args, "--ca").ok_or("--ca is required")?)?;
    let tls = tonic::transport::ServerTlsConfig::new()
        .identity(tonic::transport::Identity::from_pem(cert, key))
        .client_ca_root(tonic::transport::Certificate::from_pem(ca));
    Server::builder()
        .tls_config(tls)?
        .add_service(proto::runtime_bridge_server::RuntimeBridgeServer::new(
            VmService { vm },
        ))
        .serve(address)
        .await?;
    Ok(())
}

fn timed_command(command: &str, args: &[&str]) -> Command {
    let mut process = Command::new("timeout");
    process.arg("--kill-after=2s").arg(BLOCK_TIMEOUT);
    #[cfg(target_os = "linux")]
    if env::var("LAZYGRAM_NATIVE_SANDBOX").as_deref() != Ok("0") {
        process
            .arg("unshare")
            .args([
                "--user",
                "--map-root-user",
                "--mount",
                "--pid",
                "--fork",
                "--mount-proc",
            ])
            .arg(command)
            .args(args);
    } else {
        process.arg(command);
        process.args(args);
    }
    #[cfg(not(target_os = "linux"))]
    process.arg(command).args(args);
    #[cfg(unix)]
    unsafe {
        process.pre_exec(|| {
            let cpu = libc::rlimit {
                rlim_cur: 35,
                rlim_max: 35,
            };
            let memory = libc::rlimit {
                rlim_cur: native_memory_limit(),
                rlim_max: native_memory_limit(),
            };
            let files = libc::rlimit {
                rlim_cur: native_file_limit(),
                rlim_max: native_file_limit(),
            };
            let processes = libc::rlimit {
                rlim_cur: native_process_limit(),
                rlim_max: native_process_limit(),
            };
            if libc::setrlimit(libc::RLIMIT_CPU, &cpu) != 0
                || libc::setrlimit(libc::RLIMIT_AS, &memory) != 0
                || libc::setrlimit(libc::RLIMIT_NOFILE, &files) != 0
                || libc::setrlimit(libc::RLIMIT_NPROC, &processes) != 0
                || libc::prctl(libc::PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0) != 0
            {
                return Err(std::io::Error::last_os_error());
            }
            Ok(())
        });
    }
    process
}

fn bounded_output(mut process: Command, label: &str) -> Result<Output, String> {
    let limit = block_output_limit();
    let read_limit = u64::try_from(limit).unwrap_or(u64::MAX).saturating_add(1);
    process.stdout(Stdio::piped()).stderr(Stdio::piped());
    let mut child = process.spawn().map_err(|e| format!("{label}: {e}"))?;
    let stdout = child
        .stdout
        .take()
        .ok_or_else(|| format!("{label}: missing stdout pipe"))?;
    let stderr = child
        .stderr
        .take()
        .ok_or_else(|| format!("{label}: missing stderr pipe"))?;
    let stdout_reader = std::thread::spawn(move || {
        let mut bytes = Vec::new();
        stdout
            .take(read_limit)
            .read_to_end(&mut bytes)
            .map(|_| bytes)
    });
    let stderr_reader = std::thread::spawn(move || {
        let mut bytes = Vec::new();
        stderr
            .take(read_limit)
            .read_to_end(&mut bytes)
            .map(|_| bytes)
    });
    let status = child.wait().map_err(|e| format!("{label}: {e}"))?;
    let stdout = stdout_reader
        .join()
        .map_err(|_| format!("{label}: stdout reader panicked"))?
        .map_err(|e| format!("{label} stdout: {e}"))?;
    let stderr = stderr_reader
        .join()
        .map_err(|_| format!("{label}: stderr reader panicked"))?
        .map_err(|e| format!("{label} stderr: {e}"))?;
    if stdout.len() > limit || stderr.len() > limit {
        return Err(format!("native block output exceeds {limit} bytes"));
    }
    Ok(Output {
        status,
        stdout,
        stderr,
    })
}

fn apply_block_environment(command: &mut Command, input: Option<&str>) {
    let path = env::var_os("PATH");
    let home = env::var_os("HOME");
    let bot_token = env::var_os("LAZYGRAM_BOT_TOKEN").or_else(|| env::var_os("TELEGRAM_BOT_TOKEN"));
    let chat_id = env::var_os("LAZYGRAM_CHAT_ID");
    let proxies: Vec<(&str, Option<std::ffi::OsString>)> = [
        ("HTTP_PROXY", env::var_os("HTTP_PROXY")),
        ("HTTPS_PROXY", env::var_os("HTTPS_PROXY")),
        ("ALL_PROXY", env::var_os("ALL_PROXY")),
        ("NO_PROXY", env::var_os("NO_PROXY")),
        ("http_proxy", env::var_os("http_proxy")),
        ("https_proxy", env::var_os("https_proxy")),
        ("all_proxy", env::var_os("all_proxy")),
        ("no_proxy", env::var_os("no_proxy")),
    ]
    .into_iter()
    .filter(|(_, value)| value.is_some())
    .collect();
    command.env_clear();
    if let Some(path) = path {
        command.env("PATH", path);
    }
    if let Some(home) = home {
        command.env("HOME", home);
    }
    if let Some(input) = input {
        command.env("LAZYGRAM_TEXT", input);
    }
    if let Some(token) = bot_token {
        command.env("LAZYGRAM_BOT_TOKEN", token);
    }
    if let Some(chat_id) = chat_id {
        command.env("LAZYGRAM_CHAT_ID", chat_id);
    }
    for (name, value) in proxies {
        if let Some(value) = value {
            command.env(name, value);
        }
    }
}

struct ProcessBridge {
    blocks: HashMap<(String, String), String>,
    dependencies: HashMap<(String, String), Vec<String>>,
}

struct TempCleanup(PathBuf);

impl Drop for TempCleanup {
    fn drop(&mut self) {
        let _ = fs::remove_dir_all(&self.0);
    }
}

impl ProcessBridge {
    fn new(program: &Program) -> Self {
        Self {
            blocks: program
                .blocks
                .iter()
                .map(|b| ((b.language.clone(), b.name.clone()), b.source.clone()))
                .collect(),
            dependencies: program
                .blocks
                .iter()
                .map(|b| ((b.language.clone(), b.name.clone()), b.dependencies.clone()))
                .collect(),
        }
    }
    fn temp_dir(&self, lang: &str, name: &str) -> Result<PathBuf, String> {
        let stamp = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .map_err(|e| e.to_string())?
            .as_nanos();
        let dir = env::temp_dir().join(format!("lazygram-{lang}-{name}-{stamp}"));
        fs::create_dir_all(&dir).map_err(|e| e.to_string())?;
        Ok(dir)
    }
    fn run_python(
        &self,
        source: &str,
        dependencies: &[String],
        name: &str,
        input: &str,
    ) -> Result<String, String> {
        let dir = self.temp_dir("py", name)?;
        let _cleanup = TempCleanup(dir.clone());
        let file = dir.join("block.py");
        fs::write(&file, source).map_err(|e| e.to_string())?;
        let site = install_python_dependencies(dependencies)?;
        let file_str = file.to_str().ok_or("invalid Python temp path")?;
        let mut process = timed_command("python3", &[file_str]);
        apply_block_environment(&mut process, Some(input));
        if let Some(site) = site {
            process.env("PYTHONPATH", site);
        }
        let output = bounded_output(process, "python3")?;
        if !output.status.success() {
            return Err(String::from_utf8_lossy(&output.stderr).trim().to_owned());
        }
        Ok(String::from_utf8_lossy(&output.stdout).trim().to_owned())
    }

    fn run_node(
        &self,
        source: &str,
        dependencies: &[String],
        lang: &str,
        name: &str,
        input: &str,
    ) -> Result<String, String> {
        let dir = self.temp_dir(lang, name)?;
        let _cleanup = TempCleanup(dir.clone());
        let file = dir.join(if lang == "ts" { "block.ts" } else { "block.js" });
        fs::write(&file, source).map_err(|e| e.to_string())?;
        install_npm_dependencies(&dir, dependencies)?;
        let file_str = file.to_str().ok_or("invalid JavaScript temp path")?;
        let tsx_bin = dir.join("node_modules/.bin/tsx");
        let tsx_str = tsx_bin.to_str().ok_or("invalid tsx path")?;
        let args: Vec<&str> = if lang == "ts" {
            if dependencies.iter().any(|dependency| dependency == "tsx") {
                vec![tsx_str, file_str]
            } else {
                vec!["--experimental-strip-types", file_str]
            }
        } else {
            vec![file_str]
        };
        let mut process = timed_command("node", &args);
        apply_block_environment(&mut process, Some(input));
        if !dependencies.is_empty() {
            process.env("NODE_PATH", dir.join("node_modules"));
        }
        let mut output = bounded_output(process, "node")?;
        if lang == "ts"
            && !output.status.success()
            && String::from_utf8_lossy(&output.stderr).contains("Out of memory")
        {
            // Some constrained hosts cannot reserve the WebAssembly memory used
            // by TypeScript transpilers. A TS block that is also valid JavaScript
            // can still run without transpilation; preserve the declared
            // dependency installation and retry that exact source with Node.
            let plain_file = dir.join("block.js");
            fs::write(&plain_file, source).map_err(|e| e.to_string())?;
            let plain_file_str = plain_file
                .to_str()
                .ok_or("invalid plain JavaScript temp path")?;
            let mut fallback = timed_command("node", &[plain_file_str]);
            apply_block_environment(&mut fallback, Some(input));
            if !dependencies.is_empty() {
                fallback.env("NODE_PATH", dir.join("node_modules"));
            }
            output = bounded_output(fallback, "node TypeScript fallback")?;
        }
        if !output.status.success() {
            return Err(String::from_utf8_lossy(&output.stderr).trim().to_owned());
        }
        Ok(String::from_utf8_lossy(&output.stdout).trim().to_owned())
    }

    fn run_go(
        &self,
        source: &str,
        dependencies: &[String],
        name: &str,
        input: &str,
    ) -> Result<String, String> {
        let dir = self.temp_dir("go", name)?;
        let _cleanup = TempCleanup(dir.clone());
        let file = dir.join("block.go");
        fs::write(&file, source).map_err(|e| e.to_string())?;
        if !dependencies.is_empty() {
            let mut init = timed_command("go", &["mod", "init", "lazygram/block"]);
            init.current_dir(&dir);
            apply_block_environment(&mut init, None);
            if !init
                .status()
                .map_err(|e| format!("go mod init: {e}"))?
                .success()
            {
                return Err("go mod init failed".into());
            }
            let mut get = timed_command("go", &["get"]);
            get.args(dependencies.iter().map(String::as_str));
            get.current_dir(&dir);
            apply_block_environment(&mut get, None);
            if !get.status().map_err(|e| format!("go get: {e}"))?.success() {
                return Err("go dependency installation failed".into());
            }
        }
        let file_str = file.to_str().ok_or("invalid Go temp path")?;
        let mut process = timed_command("go", &["run", file_str]);
        process.current_dir(&dir);
        apply_block_environment(&mut process, Some(input));
        let output = bounded_output(process, "go")?;
        if !output.status.success() {
            return Err(String::from_utf8_lossy(&output.stderr).trim().to_owned());
        }
        Ok(String::from_utf8_lossy(&output.stdout).trim().to_owned())
    }

    fn run_ruby(
        &self,
        source: &str,
        dependencies: &[String],
        name: &str,
        input: &str,
    ) -> Result<String, String> {
        let dir = self.temp_dir("rb", name)?;
        let _cleanup = TempCleanup(dir.clone());
        let file = dir.join("block.rb");
        let gems = dir.join("gems");
        fs::write(&file, source).map_err(|e| e.to_string())?;
        if !dependencies.is_empty() {
            fs::create_dir_all(&gems).map_err(|e| e.to_string())?;
            let mut install = timed_command("gem", &["install", "--no-document", "--install-dir"]);
            install.arg(&gems);
            install.args(dependencies);
            apply_block_environment(&mut install, None);
            if !install
                .status()
                .map_err(|e| format!("gem install: {e}"))?
                .success()
            {
                return Err("Ruby dependency installation failed".into());
            }
        }
        let file_str = file.to_str().ok_or("invalid Ruby temp path")?;
        let mut process = timed_command("ruby", &[file_str]);
        apply_block_environment(&mut process, Some(input));
        if !dependencies.is_empty() {
            process.env("GEM_HOME", &gems);
            process.env("GEM_PATH", &gems);
        }
        let output = bounded_output(process, "ruby")?;
        if !output.status.success() {
            return Err(String::from_utf8_lossy(&output.stderr).trim().to_owned());
        }
        Ok(String::from_utf8_lossy(&output.stdout).trim().to_owned())
    }

    fn run_lua(
        &self,
        source: &str,
        dependencies: &[String],
        name: &str,
        input: &str,
    ) -> Result<String, String> {
        let dir = self.temp_dir("lua", name)?;
        let _cleanup = TempCleanup(dir.clone());
        let tree = dir.join("rocks");
        if !dependencies.is_empty() {
            fs::create_dir_all(&tree).map_err(|e| e.to_string())?;
            for dependency in dependencies {
                let tree_str = tree.to_str().ok_or("invalid LuaRocks tree")?;
                let lua_dir =
                    env::var("LAZYGRAM_LUA_DIR").unwrap_or_else(|_| "/usr/local/lua-5.5.1".into());
                let mut install = timed_command(
                    "luarocks",
                    &[
                        "--tree",
                        tree_str,
                        "--lua-version",
                        "5.5",
                        "--lua-dir",
                        &lua_dir,
                        "install",
                        dependency,
                    ],
                );
                apply_block_environment(&mut install, None);
                install.env("LUA_INCDIR", format!("{lua_dir}/include"));
                install.env("LUA_LIBDIR", format!("{lua_dir}/lib"));
                let installed = install
                    .status()
                    .map_err(|e| format!("luarocks: {e}"))?
                    .success();
                if !installed {
                    // Some hosts ship LuaRocks compiled only for Lua 5.1 while
                    // lazygram embeds/runs Lua 5.5. Pure-Lua rocks are ABI
                    // independent, so install them into the same isolated tree
                    // with the available LuaRocks and expose that tree below.
                    let mut fallback = timed_command(
                        "luarocks",
                        &[
                            "--tree",
                            tree_str,
                            "--lua-version",
                            "5.1",
                            "install",
                            dependency,
                        ],
                    );
                    apply_block_environment(&mut fallback, None);
                    if !fallback
                        .status()
                        .map_err(|e| format!("luarocks fallback: {e}"))?
                        .success()
                    {
                        return Err(format!("Lua dependency installation failed: {dependency}"));
                    }
                }
            }
        }
        let script = format!("local text = os.getenv('LAZYGRAM_TEXT') or ''\n{source}");
        let mut process = timed_command("lua5.5", &["-e", &script]);
        apply_block_environment(&mut process, Some(input));
        if !dependencies.is_empty() {
            let root = tree.to_string_lossy();
            process.env(
                "LUA_PATH",
                format!(
                    "{root}/share/lua/5.5/?.lua;{root}/share/lua/5.5/?/init.lua;{root}/share/lua/5.1/?.lua;{root}/share/lua/5.1/?/init.lua;;"
                ),
            );
            process.env(
                "LUA_CPATH",
                format!("{root}/lib/lua/5.5/?.so;{root}/lib/lua/5.1/?.so;;"),
            );
        }
        let mut output = bounded_output(process, "lua5.5")?;
        // LuaRocks on some hosts can only build native rocks for Lua 5.1.
        // Never load those modules into Lua 5.5: retry the complete block with
        // the matching interpreter instead. This keeps ABI boundaries explicit
        // while retaining support for libraries such as telegram-bot-lua.
        if !output.status.success() && !dependencies.is_empty() {
            let root = tree.to_string_lossy();
            let mut fallback = timed_command("lua5.1", &["-e", &script]);
            apply_block_environment(&mut fallback, Some(input));
            fallback.env(
                "LUA_PATH",
                format!(
                    "{root}/share/lua/5.1/?.lua;{root}/share/lua/5.1/?/init.lua;{root}/share/lua/5.5/?.lua;{root}/share/lua/5.5/?/init.lua;;"
                ),
            );
            fallback.env(
                "LUA_CPATH",
                format!("{root}/lib/lua/5.1/?.so;{root}/lib/lua/5.5/?.so;;"),
            );
            output = bounded_output(fallback, "lua5.1 fallback")?;
        }
        if !output.status.success() {
            return Err(String::from_utf8_lossy(&output.stderr).trim().to_owned());
        }
        Ok(String::from_utf8_lossy(&output.stdout).trim().to_owned())
    }

    fn run_rust(
        &self,
        source: &str,
        dependencies: &[String],
        name: &str,
        input: &str,
    ) -> Result<String, String> {
        let dir = self.temp_dir("rs", name)?;
        let _cleanup = TempCleanup(dir.clone());
        fs::create_dir_all(dir.join("src")).map_err(|e| e.to_string())?;
        let dependency_lines = dependencies
            .iter()
            .map(|d| format!("{d} = \"*\"\n"))
            .collect::<String>();
        fs::write(dir.join("Cargo.toml"), format!("[package]\nname = \"lazygram_block\"\nversion = \"0.3.3\"\nedition = \"2021\"\n[dependencies]\n{dependency_lines}"))
            .map_err(|e| e.to_string())?;
        fs::write(dir.join("src/main.rs"), source).map_err(|e| e.to_string())?;
        let mut process = timed_command("cargo", &["run", "--quiet"]);
        process.current_dir(&dir);
        apply_block_environment(&mut process, Some(input));
        let output = bounded_output(process, "cargo")?;
        if !output.status.success() {
            return Err(String::from_utf8_lossy(&output.stderr).trim().to_owned());
        }
        Ok(String::from_utf8_lossy(&output.stdout).trim().to_owned())
    }
}

fn install_python_dependencies(dependencies: &[String]) -> Result<Option<String>, String> {
    if dependencies.is_empty() {
        return Ok(None);
    }
    let home = env::var_os("HOME").ok_or("HOME is required for the dependency cache")?;
    let cache = PathBuf::from(home).join(".cache/lazygram/python");
    let key = dependencies
        .join("\n")
        .bytes()
        .fold(0xcbf29ce484222325u64, |hash, byte| {
            (hash ^ u64::from(byte)).wrapping_mul(0x100000001b3)
        });
    let root = cache.join(format!("{key:016x}"));
    let site = root.join("site-packages");
    let marker = root.join(".ready");
    if !marker.exists() {
        fs::create_dir_all(&site).map_err(|e| format!("create dependency cache: {e}"))?;
        let site_arg = site.to_str().ok_or("invalid dependency cache path")?;
        let mut install = Command::new("timeout");
        install.args(["--kill-after=5s", "300s", "python3", "-m", "pip", "install"]);
        install.args([
            "--disable-pip-version-check",
            "--no-input",
            "--target",
            site_arg,
        ]);
        install.args(dependencies);
        apply_block_environment(&mut install, None);
        let output = bounded_output(install, "dependency installer")?;
        if !output.status.success() {
            return Err(format!(
                "Python dependency installation failed: {}",
                String::from_utf8_lossy(&output.stderr).trim()
            ));
        }
        fs::write(&marker, dependencies.join("\n"))
            .map_err(|e| format!("write dependency cache marker: {e}"))?;
    }
    Ok(Some(site.to_string_lossy().into_owned()))
}

fn install_npm_dependencies(dir: &PathBuf, dependencies: &[String]) -> Result<(), String> {
    if dependencies.is_empty() {
        return Ok(());
    }
    let marker = dir.join("node_modules/.lazygram-ready");
    if marker.exists() {
        return Ok(());
    }
    let mut install = Command::new("timeout");
    install.args([
        "--kill-after=5s",
        "300s",
        "npm",
        "install",
        "--no-package-lock",
        "--no-save",
    ]);
    install.args(dependencies);
    install.current_dir(dir);
    apply_block_environment(&mut install, None);
    let output = bounded_output(install, "npm dependency installer")?;
    if !output.status.success() {
        return Err(format!(
            "npm dependency installation failed: {}",
            String::from_utf8_lossy(&output.stderr).trim()
        ));
    }
    fs::write(marker, dependencies.join("\n"))
        .map_err(|e| format!("write npm dependency marker: {e}"))?;
    Ok(())
}
impl Bridge for ProcessBridge {
    fn call(&mut self, language: &str, name: &str, input: &str) -> Result<String, String> {
        let source = self
            .blocks
            .get(&(language.to_owned(), name.to_owned()))
            .ok_or_else(|| format!("missing block {language}:{name}"))?
            .clone();
        let dependencies = self
            .dependencies
            .get(&(language.to_owned(), name.to_owned()))
            .cloned()
            .unwrap_or_default();
        match language {
            "lua" => self.run_lua(&source, &dependencies, name, input),
            "py" => self.run_python(&source, &dependencies, name, input),
            "rb" | "ruby" => self.run_ruby(&source, &dependencies, name, input),
            "js" => self.run_node(&source, &dependencies, "js", name, input),
            "ts" => self.run_node(&source, &dependencies, "ts", name, input),
            "go" => self.run_go(&source, &dependencies, name, input),
            "rs" => self.run_rust(&source, &dependencies, name, input),
            "cpp" => {
                let dir = self.temp_dir("cpp", name)?;
                let _cleanup = TempCleanup(dir.clone());
                let file = dir.join("block.cpp");
                let bin = dir.join("block");
                fs::write(&file, source).map_err(|e| e.to_string())?;
                let file_arg = file.to_str().ok_or("invalid c++ path")?;
                let bin_arg = bin.to_str().ok_or("invalid c++ binary path")?;
                let mut compiler_args = vec![
                    "-std=c++20".to_owned(),
                    file_arg.to_owned(),
                    "-O2".to_owned(),
                    "-o".to_owned(),
                    bin_arg.to_owned(),
                ];
                if !dependencies.is_empty() {
                    let mut pkg_config = Command::new("pkg-config");
                    pkg_config.args(["--cflags", "--libs"]).args(&dependencies);
                    let flags = bounded_output(pkg_config, "pkg-config")?;
                    if !flags.status.success() {
                        return Err(format!(
                            "C++ dependency resolution failed: {}",
                            String::from_utf8_lossy(&flags.stderr).trim()
                        ));
                    }
                    compiler_args.extend(
                        String::from_utf8_lossy(&flags.stdout)
                            .split_whitespace()
                            .map(str::to_owned),
                    );
                }
                let compiler_refs = compiler_args.iter().map(String::as_str).collect::<Vec<_>>();
                let mut compiler = timed_command("g++", &compiler_refs);
                apply_block_environment(&mut compiler, None);
                let status = compiler.status().map_err(|e| e.to_string())?;
                if !status.success() {
                    return Err("g++ failed".into());
                }
                let mut process = timed_command(bin_arg, &[]);
                apply_block_environment(&mut process, Some(input));
                let output = bounded_output(process, "C++ block")?;
                let _ = fs::remove_dir_all(dir);
                if output.status.success() {
                    Ok(String::from_utf8_lossy(&output.stdout).trim().into())
                } else {
                    Err(String::from_utf8_lossy(&output.stderr).trim().into())
                }
            }
            _ => Err(format!("unsupported language block: {language}")),
        }
    }
}

fn allowed_permissions(args: &[String]) -> PermissionSet {
    let mut permissions = PermissionSet::default();
    let mut index = 1;
    while index < args.len() {
        let block_value = if args[index] == "--allow-block" {
            index += 1;
            args.get(index).map(String::as_str)
        } else {
            args[index].strip_prefix("--allow-block=")
        };
        if let Some(block_value) = block_value {
            let block = block_value.replace(':', ".");
            let block = block.strip_prefix("block.").unwrap_or(&block);
            permissions = permissions.allow(&format!("block.{block}"));
        }
        index += 1;
    }
    if let Ok(value) = env::var("LAZYGRAM_ALLOW_BLOCKS") {
        for block in value.split(',').map(str::trim).filter(|v| !v.is_empty()) {
            let block = block.replace(':', ".");
            let block = block.strip_prefix("block.").unwrap_or(&block);
            permissions = permissions.allow(&format!("block.{block}"));
        }
    }
    permissions
}

fn main() {
    let args: Vec<String> = env::args().collect();
    if args.iter().any(|arg| arg == "--help" || arg == "-h") {
        println!(
            "lazygram 0.3.3\n\nUsage: lazygram [OPTIONS] [BOT_FILE]\n\nOptions:\n    --stdin                         Read updates from standard input\n    --framed                        Use length-framed stdin/stdout responses\n    --grpc                          Serve the internal gRPC runtime bridge\n    --quiet                         Suppress the startup summary\n    --allow-block <LANG:NAME>       Allow a native language block\n    --help                          Show this help message"
        );
        return;
    }
    if let Some(value) = arg_value(&args, "--native-max-output-bytes") {
        unsafe { env::set_var("LAZYGRAM_NATIVE_MAX_OUTPUT_BYTES", value) };
    }
    if let Some(value) = arg_value(&args, "--native-max-processes") {
        unsafe { env::set_var("LAZYGRAM_NATIVE_MAX_PROCESSES", value) };
    }
    let grpc_mode = args.iter().any(|a| a == "--grpc");
    let stdin_mode = args.iter().any(|a| a == "--stdin");
    let framed = args.iter().any(|a| a == "--framed");
    let quiet = args.iter().any(|a| a == "--quiet" || a == "--stdin");
    let path = bot_file_arg(&args).unwrap_or("bot.lz");
    let src = fs::read_to_string(path).expect("read .lz");
    let p = parse(&src).unwrap_or_else(|e| {
        for x in e {
            eprintln!("{}: {}", x.line, x.message);
        }
        std::process::exit(2)
    });
    let c = compile_with_permissions(&p, &allowed_permissions(&args)).unwrap_or_else(|e| {
        for x in e {
            eprintln!("{}: {}", x.line, x.message);
        }
        std::process::exit(3)
    });
    if !quiet {
        println!(
            "lazygram loaded {} routes / {} bytecode ops",
            p.routes.len(),
            c.ops.len()
        );
    }
    let mut vm = Vm {
        code: c,
        bridge: ProcessBridge::new(&p),
        queue: Default::default(),
    };
    if grpc_mode {
        let vm = Arc::new(Mutex::new(vm));
        let runtime = tokio::runtime::Runtime::new().expect("create tokio runtime");
        if let Err(error) = runtime.block_on(serve_grpc(vm, &args)) {
            eprintln!("gRPC VM: {error}");
            std::process::exit(4);
        }
        return;
    }
    if stdin_mode {
        let stdin = io::stdin();
        for line in stdin.lock().lines() {
            let input = match line {
                Ok(value) => value,
                Err(error) => {
                    eprintln!("stdin: {error}");
                    break;
                }
            };
            if input == "__lazygram_shutdown__" {
                break;
            }
            match vm.dispatch(&input) {
                Ok(Some(output)) if framed => {
                    print!("{}:", output.len());
                    print!("{output}");
                    println!();
                }
                Ok(Some(output)) => println!("{output}"),
                Ok(None) if framed => println!("0:"),
                Ok(None) => println!(),
                Err(error) => {
                    eprintln!("dispatch: {error}");
                    if framed {
                        println!("0:");
                    }
                }
            }
            let _ = io::stdout().flush();
        }
        return;
    }

    let mut inputs: Vec<String> = p
        .routes
        .iter()
        .filter(|r| r.pattern.starts_with('/'))
        .map(|r| r.pattern.clone())
        .collect();
    inputs.push("hello".into());
    for input in inputs {
        if let Ok(Some(out)) = vm.dispatch(&input) {
            println!("{input} -> {out}");
        }
    }
}

#[cfg(test)]
mod cli_args_tests {
    use super::{arg_value, bot_file_arg};

    #[test]
    fn allow_block_operand_is_not_mistaken_for_bot_file() {
        let args = ["lazygram", "--allow-block", "py:reply", "bot.lz"].map(str::to_owned);
        assert_eq!(bot_file_arg(&args), Some("bot.lz"));
    }

    #[test]
    fn native_output_limit_operand_is_not_mistaken_for_bot_file() {
        let args = ["lazygram", "--native-max-output-bytes", "2048", "bot.lz"].map(str::to_owned);
        assert_eq!(bot_file_arg(&args), Some("bot.lz"));
    }

    #[test]
    fn equals_form_options_keep_the_bot_file_positional_argument() {
        let args = [
            "lazygram",
            "--allow-block=py:reply",
            "--listen=127.0.0.1:9091",
            "bot.lz",
        ]
        .map(str::to_owned);
        assert_eq!(bot_file_arg(&args), Some("bot.lz"));
        assert_eq!(
            arg_value(&args, "--allow-block").as_deref(),
            Some("py:reply")
        );
        assert_eq!(
            arg_value(&args, "--listen").as_deref(),
            Some("127.0.0.1:9091")
        );
    }
}

#[cfg(all(test, unix))]
mod output_limit_tests {
    use super::{block_output_limit, bounded_output};
    use std::process::Command;

    #[test]
    fn rejects_output_larger_than_configured_limit() {
        let mut command = Command::new("head");
        command
            .arg("-c")
            .arg((block_output_limit() + 1).to_string())
            .arg("/dev/zero");
        let error = bounded_output(command, "test block").unwrap_err();
        assert!(error.contains("exceeds"), "unexpected error: {error}");
    }
}
