use buffa::Message;
use buffa_codegen::{CodeGenConfig, FdsEmbedding, GeneratedFileKind, IncludeMode};
use buffa_descriptor::generated::descriptor::{FileDescriptorProto, FileDescriptorSet};
use std::{collections::BTreeSet, env, fs, path::PathBuf};

fn main() {
    generate_attention_contract();
    if std::env::var("CARGO_CFG_TARGET_OS").as_deref() == Ok("macos") {
        cc::Build::new()
            .file("src/speech_macos.m")
            .flag("-fobjc-arc")
            .flag("-fblocks")
            .compile("kent_speech_macos");
        for framework in [
            "Foundation",
            "AVFoundation",
            "Accelerate",
            "CoreMedia",
            "UniformTypeIdentifiers",
        ] {
            println!("cargo:rustc-link-lib=framework={framework}");
        }
        println!("cargo:rerun-if-changed=src/speech_macos.h");
        println!("cargo:rerun-if-changed=src/speech_macos.m");
    }
    tauri_build::build()
}

fn generate_attention_contract() {
    const DESCRIPTOR: &str = "../../../shared/protoapi/gen/kent_api.binpb";
    const VERSION: &str = "../../../shared/protocol/version.json";
    println!("cargo:rerun-if-changed={DESCRIPTOR}");
    println!("cargo:rerun-if-changed={VERSION}");
    let version: serde_json::Value = serde_json::from_slice(&fs::read(VERSION).unwrap()).unwrap();
    println!(
        "cargo:rustc-env=KENT_PROTOCOL_VERSION={}",
        version["version"].as_str().expect("Kent protocol version")
    );
    let set = FileDescriptorSet::decode_from_slice(&fs::read(DESCRIPTOR).unwrap()).unwrap();
    let mut imports = BTreeSet::new();
    for name in [
        "kent/api/connection/connection.proto",
        "kent/api/workflow_task/attention.proto",
    ] {
        collect_imports(&set.file, name, &mut imports);
    }
    let files: Vec<_> = set
        .file
        .into_iter()
        .filter(|file| {
            file.name
                .as_deref()
                .is_some_and(|name| imports.contains(name))
        })
        .collect();
    let generate: Vec<_> = imports
        .into_iter()
        .filter(|name| !name.starts_with("google/protobuf/"))
        .collect();
    let mut config = CodeGenConfig::default();
    config.generate_json = true;
    config.generate_reflection = true;
    config.generate_reflection_vtable = true;
    config.shared_descriptor_pool = true;
    let out = PathBuf::from(env::var_os("OUT_DIR").unwrap());
    let mut packages = Vec::new();
    for file in buffa_codegen::generate(&files, &generate, &config).unwrap() {
        fs::write(out.join(&file.name), file.content).unwrap();
        if file.kind == GeneratedFileKind::PackageMod {
            packages.push((file.name, file.package));
        }
    }
    let mut module = buffa_codegen::generate_module_tree(&packages, IncludeMode::OutDir, false);
    let descriptors = buffa_codegen::encode_descriptor_set(&files, &[]);
    fs::write(out.join("attention.binpb"), descriptors).unwrap();
    module.push_str(&buffa_codegen::shared_descriptor_root_module(
        &[],
        FdsEmbedding::Sidecar {
            file_name: "attention.binpb",
            mode: IncludeMode::OutDir,
        },
        None,
    ));
    fs::write(out.join("attention_contract.rs"), module).unwrap();
}

fn collect_imports(files: &[FileDescriptorProto], name: &str, imports: &mut BTreeSet<String>) {
    if imports.insert(name.to_owned()) {
        let file = files
            .iter()
            .find(|file| file.name.as_deref() == Some(name))
            .unwrap_or_else(|| panic!("Missing Kent descriptor dependency {name}"));
        for dependency in &file.dependency {
            collect_imports(files, dependency, imports);
        }
    }
}
