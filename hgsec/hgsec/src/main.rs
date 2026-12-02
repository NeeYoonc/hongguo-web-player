use std::io::Read;

use hongguo_api::client::ApiEnv;
use hongguo_api::play_url::{fetch_play_url, register_content_type};
use hongguo_api::stream_pick::DecoderCapability;
use hongguo_common::model::ProxyConfig;
use hongguo_signer::device::DeviceProfile;

#[derive(serde::Deserialize)]
struct Input {
    vid: String,
    content_type: i64,
    #[serde(default)]
    definition: Option<u32>,
    #[serde(default)]
    cookie: Option<String>,
    #[serde(default)]
    x_tt_token: Option<String>,
    #[serde(default)]
    proxy: Option<String>,
    device: serde_json::Value,
    #[serde(default)]
    register: bool,
    #[serde(default)]
    anonymous: bool,
    #[serde(default)]
    scene: Option<String>,
    #[serde(default)]
    device_file: Option<String>,
}

#[tokio::main]
async fn main() {
    env_logger::Builder::from_env(env_logger::Env::default().default_filter_or("info")).init();
    let mut raw = String::new();
    std::io::stdin()
        .read_to_string(&mut raw)
        .expect("read stdin");
    let input: Input = serde_json::from_str(&raw).expect("bad input json");

    let mut device: DeviceProfile = match input.device_file.as_deref() {
        Some(path) if std::path::Path::new(path).exists() => {
            let text = std::fs::read_to_string(path).expect("read device file");
            serde_json::from_str(&text).expect("bad device file")
        }
        _ => serde_json::from_value(input.device.clone()).expect("bad device profile"),
    };
    let proxy_url = input.proxy.clone().unwrap_or_default();
    let proxy = ProxyConfig {
        mode: if proxy_url.is_empty() {
            hongguo_common::model::settings::ProxyMode::Direct
        } else {
            hongguo_common::model::settings::ProxyMode::Manual
        },
        url: proxy_url,
    };
    let env = ApiEnv {
        proxy,
        device: device.clone(),
        cookie: input.cookie.clone(),
        x_tt_token: input.x_tt_token.clone(),
    };

    if input.register {
        let material = hongguo_api::register::RegisterMaterial::mint();
        let now_ms = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .unwrap()
            .as_millis() as u64;
        match hongguo_api::register::register_material(
            &env,
            &material,
            hongguo_api::register::REGISTER_ORIGIN,
            now_ms,
        )
        .await
        {
            Ok(result) => {
                eprintln!(
                    "registered device_id={} iid={} ttreq={}",
                    result.device_id,
                    result.install_id,
                    if result.ttreq.is_empty() { "<none>" } else { "<set>" }
                );
                device.set("device_id", &result.device_id);
                device.set("iid", &result.install_id);
                device.set("cdid", &result.cdid);
                device.set("openudid", &result.openudid);
                device.set_ttreq(Some(result.ttreq.clone()));
                eprintln!("new device: {}", serde_json::to_string(&device).unwrap());
                if let Some(path) = input.device_file.as_deref() {
                    let _ = std::fs::write(path, serde_json::to_string(&device).unwrap());
                }
            }
            Err(error) => {
                eprintln!("register failed: {error:?}");
                std::process::exit(2);
            }
        }
    }
    let env = ApiEnv {
        proxy: env.proxy,
        device,
        cookie: if input.anonymous { None } else { env.cookie },
        x_tt_token: if input.anonymous { None } else { env.x_tt_token },
    };

    register_content_type(&input.vid, input.content_type);
    if let Some(scene) = input.scene.as_deref() {
        let scene = if scene == "preload" {
            hongguo_api::params::PlayerModelScene::Preload
        } else {
            hongguo_api::params::PlayerModelScene::Player
        };
        let mut map = std::collections::BTreeMap::new();
        map.insert(input.content_type.to_string(), vec![input.vid.clone()]);
        match hongguo_api::play_url::fetch_play_scene(&map, scene, DecoderCapability::full(), &env)
            .await
        {
            Ok(hits) => eprintln!("scene hits={hits}"),
            Err(error) => eprintln!("scene error: {error:?}"),
        }
    }
    match fetch_play_url(&input.vid, input.definition, DecoderCapability::full(), &env).await {
        Ok(play) => {
            let definitions: Vec<serde_json::Value> = play
                .definitions
                .iter()
                .map(|d| serde_json::json!({"quality": d.value, "width": d.width, "height": d.height}))
                .collect();
            println!(
                "{}",
                serde_json::json!({
                    "ok": true,
                    "play": {
                        "url": play.url,
                        "encrypted": play.encrypted,
                        "keyHex": hex(&play.key_material),
                        "codec": play.codec,
                        "definition": play.definition,
                        "definitions": definitions,
                        "fileHash": play.file_hash,
                    }
                })
            );
        }
        Err(error) => {
            println!("{}", serde_json::json!({"ok": false, "error": format!("{error:?}")}));
            std::process::exit(1);
        }
    }
}

fn hex(bytes: &[u8]) -> String {
    let mut out = String::with_capacity(bytes.len() * 2);
    for b in bytes {
        out.push_str(&format!("{b:02x}"));
    }
    out
}
