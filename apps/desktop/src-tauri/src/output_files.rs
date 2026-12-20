use std::fs::{self, File};
use std::io::{BufReader, Read};
use std::path::{Component, Path, PathBuf};

const PREVIEW_MAX_BYTES: u64 = 20 * 1024 * 1024;

#[derive(serde::Deserialize)]
#[serde(untagged, deny_unknown_fields)]
pub enum OutputFileTarget {
    Path {
        path: String,
        #[serde(rename = "basePath")]
        base_path: Option<String>,
    },
    Parameter {
        #[serde(rename = "parameterValue")]
        value: String,
    },
    FileUrl {
        #[serde(rename = "fileUrl")]
        file_url: tauri::Url,
    },
}

impl OutputFileTarget {
    pub fn resolve(&self) -> Result<Option<PathBuf>, String> {
        match self {
            Self::FileUrl { file_url } => resolve_file_url(file_url),
            Self::Path { path, base_path } => {
                super::resolve_user_file_path(path, base_path.as_deref().unwrap_or("")).map(Some)
            }
            Self::Parameter { value } => resolve_parameter_path(value),
        }
    }
}

fn resolve_file_url(url: &tauri::Url) -> Result<Option<PathBuf>, String> {
    if url.scheme() != "file"
        || url.host_str().is_some()
        || url.query().is_some()
        || url.fragment().is_some()
        || url.path().starts_with("//")
    {
        return Err("Expected a local file URL without a query or fragment.".to_string());
    }
    Ok(url.to_file_path().ok())
}

fn resolve_parameter_path(value: &str) -> Result<Option<PathBuf>, String> {
    if value.chars().any(char::is_control) {
        return Ok(None);
    }
    let path = Path::new(value);
    let candidate = if path.is_absolute() {
        Some(path.to_path_buf())
    } else if let Some(relative) = value
        .strip_prefix('~')
        .and_then(|suffix| suffix.strip_prefix(std::path::is_separator))
    {
        let relative = Path::new(relative);
        if matches!(
            relative.components().next(),
            Some(Component::Prefix(_) | Component::RootDir)
        ) || !has_filename_extension(relative)
        {
            return Ok(None);
        }
        Some(super::home_dir()?.join(relative))
    } else if value
        .get(..7)
        .is_some_and(|prefix| prefix.eq_ignore_ascii_case("file://"))
        && !value[7..].starts_with("//")
        && !value
            .chars()
            .any(|character| character.is_whitespace() || character == '\\')
    {
        tauri::Url::parse(value)
            .ok()
            .and_then(|url| resolve_file_url(&url).ok().flatten())
    } else {
        None
    };
    Ok(candidate.filter(|path| has_filename_extension(path)))
}

fn has_filename_extension(path: &Path) -> bool {
    path.extension()
        .is_some_and(|extension| !extension.to_string_lossy().trim().is_empty())
}

#[derive(serde::Serialize)]
#[serde(tag = "kind", rename_all = "snake_case")]
pub enum OutputFile {
    Unavailable,
    Missing,
    File,
    PreviewIneligible,
    PreviewFailed { diagnostic: String },
    Image { bytes: Vec<u8> },
}

#[tauri::command]
pub async fn load_output_file(value: String) -> Result<tauri::ipc::Response, String> {
    let file = tauri::async_runtime::spawn_blocking(move || load_parameter(&value))
        .await
        .map_err(|error| format!("Output file load failed: {error}"))??;
    match file {
        OutputFile::Image { bytes } => Ok(tauri::ipc::Response::new(bytes)),
        outcome => serde_json::to_string(&outcome)
            .map(tauri::ipc::Response::new)
            .map_err(|error| format!("Encode output file outcome failed: {error}")),
    }
}

fn load_parameter(value: &str) -> Result<OutputFile, String> {
    let Some(resolved) = resolve_parameter_path(value)? else {
        return Ok(OutputFile::Unavailable);
    };
    match fs::metadata(&resolved) {
        Ok(metadata) if metadata.is_file() => {}
        Ok(_) => return Ok(OutputFile::Missing),
        Err(error) if error.kind() == std::io::ErrorKind::PermissionDenied => {
            return Ok(OutputFile::Unavailable)
        }
        Err(error)
            if matches!(
                error.kind(),
                std::io::ErrorKind::NotFound
                    | std::io::ErrorKind::NotADirectory
                    | std::io::ErrorKind::InvalidFilename
            ) =>
        {
            return Ok(OutputFile::Missing)
        }
        Err(error) => return Err(format!("Read output file metadata failed: {error}")),
    }
    Ok(inspect_file(&resolved)
        .unwrap_or_else(|diagnostic| OutputFile::PreviewFailed { diagnostic }))
}

fn inspect_file(resolved: &Path) -> Result<OutputFile, String> {
    let file = File::open(resolved).map_err(|error| format!("Open output file failed: {error}"))?;
    let metadata = file
        .metadata()
        .map_err(|error| format!("Read output file metadata failed: {error}"))?;
    let reader = image::ImageReader::new(BufReader::new(file))
        .with_guessed_format()
        .map_err(|error| format!("Inspect output image format failed: {error}"))?;
    if reader.format().is_none() {
        return Ok(OutputFile::File);
    }
    if metadata.len() > PREVIEW_MAX_BYTES {
        return Ok(OutputFile::PreviewIneligible);
    }
    let mut bytes = Vec::new();
    reader
        .into_inner()
        .take(PREVIEW_MAX_BYTES + 1)
        .read_to_end(&mut bytes)
        .map_err(|error| format!("Read output image failed: {error}"))?;
    if bytes.len() as u64 > PREVIEW_MAX_BYTES {
        return Ok(OutputFile::PreviewIneligible);
    }
    Ok(OutputFile::Image { bytes })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[cfg(unix)]
    #[test]
    fn home_paths_preserve_the_literal_filename() {
        let name = "My report%20#.txt";
        let target = OutputFileTarget::Parameter {
            value: format!("~/{name}"),
        };
        assert_eq!(
            target.resolve().unwrap(),
            Some(super::super::home_dir().unwrap().join(name))
        );
    }

    #[cfg(unix)]
    #[test]
    fn exact_paths_preserve_parent_components_across_symlinks() {
        let root = tempfile::tempdir().unwrap();
        let work = root.path().join("work");
        let artifacts = root.path().join("artifacts");
        std::fs::create_dir(&work).unwrap();
        std::fs::create_dir_all(artifacts.join("build")).unwrap();
        std::os::unix::fs::symlink(artifacts.join("build"), work.join("link")).unwrap();
        let expected = b"\x89PNG\r\n\x1a\nartifact";
        std::fs::write(artifacts.join("plot.png"), expected).unwrap();
        std::fs::write(work.join("plot.png"), b"\x89PNG\r\n\x1a\nwrong").unwrap();
        match load_file(work.join("link/../plot.png").to_str().unwrap()).unwrap() {
            OutputFile::Image { bytes } => assert_eq!(bytes, expected),
            _ => panic!("absolute exact image target was not loaded"),
        }
    }

    fn load_file(path: &str) -> Result<OutputFile, String> {
        load_parameter(path)
    }

    #[test]
    fn loads_file_urls_without_a_task_root_and_decodes_exactly_once() {
        let root = tempfile::tempdir().unwrap();
        let name = if cfg!(windows) {
            "a%20#.png"
        } else {
            "a%20#?.png"
        };
        let path = root.path().join(name);
        std::fs::write(&path, b"\x89PNG\r\n\x1a\n").unwrap();
        let url = tauri::Url::from_file_path(&path).unwrap();
        let target = OutputFileTarget::Parameter {
            value: url.to_string(),
        };
        assert_eq!(target.resolve().unwrap(), Some(path));
        assert!(matches!(
            load_parameter(url.as_str()).unwrap(),
            OutputFile::Image { .. }
        ));
        assert!(OutputFileTarget::FileUrl {
            file_url: tauri::Url::parse("https://example.com/image.png").unwrap()
        }
        .resolve()
        .is_err());
    }

    #[cfg(windows)]
    #[test]
    fn file_url_retains_the_windows_drive_without_a_task_root() {
        let target = OutputFileTarget::Parameter {
            value: "file:///C:/work/a%2520%23.png".to_string(),
        };
        assert_eq!(
            target.resolve().unwrap(),
            Some(PathBuf::from(r"C:\work\a%20#.png"))
        );
    }

    #[cfg(windows)]
    #[test]
    fn accepts_native_absolute_windows_paths_without_rewriting_them() {
        for value in [
            r"C:\work\My report.txt",
            r"\\server\share\My report.txt",
            r"\\?\C:\work\My report.txt",
            r"\\?\UNC\server\share\My report.txt",
        ] {
            let resolved = resolve_parameter_path(value).unwrap().unwrap();
            assert_eq!(resolved.as_os_str(), Path::new(value).as_os_str());
        }
        for value in [
            r"C:work\report.txt",
            r"\work\report.txt",
            r"~//work/report.txt",
        ] {
            assert!(resolve_parameter_path(value).unwrap().is_none());
        }
        assert_eq!(
            resolve_parameter_path(r"~\work\report.txt").unwrap(),
            Some(super::super::home_dir().unwrap().join(r"work\report.txt"))
        );
    }

    #[cfg(windows)]
    #[test]
    fn loads_an_extended_windows_path_from_the_filesystem() {
        let root = tempfile::tempdir().unwrap();
        let path = root.path().join("report.txt");
        fs::write(&path, b"text").unwrap();
        let extended = path.canonicalize().unwrap();
        assert!(matches!(
            load_parameter(extended.to_str().unwrap()).unwrap(),
            OutputFile::File
        ));
    }

    #[test]
    fn nonlocal_urls_relative_paths_and_multiline_values_are_unavailable() {
        for value in [
            "./report.txt",
            "../report.txt",
            "file:/would-be-local/report.txt",
            "file://server/share/report.txt",
            "file:////server/share/report.txt",
            "file:///work/report.txt?line=1",
            "/work/report.txt\nfollow-up",
            "[report](/work/report.txt)",
        ] {
            assert!(
                matches!(load_parameter(value).unwrap(), OutputFile::Unavailable),
                "{value:?}"
            );
        }
    }

    #[test]
    fn loads_exact_absolute_files_and_leaves_relative_paths_unavailable() {
        let root = tempfile::tempdir().unwrap();
        // These characters are valid POSIX filenames; Windows path syntax is tested by
        // frontend classification, while actual filesystem resolution uses this platform.
        let name = if cfg!(windows) {
            "a%20#.txt"
        } else {
            "a%20#?.txt"
        };
        let path = root.path().join(name);
        std::fs::write(&path, b"text").unwrap();
        assert!(matches!(
            load_file(path.to_str().unwrap()).unwrap(),
            OutputFile::File
        ));
        assert!(matches!(
            load_file(root.path().join("missing.png").to_str().unwrap()).unwrap(),
            OutputFile::Missing
        ));
        assert!(matches!(load_file(name).unwrap(), OutputFile::Unavailable));
        assert!(matches!(
            load_file(root.path().to_str().unwrap()).unwrap(),
            OutputFile::Unavailable
        ));
    }

    #[test]
    fn ignores_native_paths_without_a_filename_extension() {
        let root = tempfile::tempdir().unwrap();
        let path = root.path().join("report");
        fs::write(&path, b"text").unwrap();
        assert!(matches!(
            load_file(path.to_str().unwrap()).unwrap(),
            OutputFile::Unavailable
        ));
    }

    #[cfg(unix)]
    #[test]
    fn distinguishes_denied_lookup_from_a_file_that_cannot_be_previewed() {
        use std::os::unix::fs::PermissionsExt;

        let root = tempfile::tempdir().unwrap();
        let directory = root.path().join("private");
        fs::create_dir(&directory).unwrap();
        let path = directory.join("report.txt");
        fs::write(&path, b"report").unwrap();
        fs::set_permissions(&path, fs::Permissions::from_mode(0o000)).unwrap();
        if File::open(&path).is_ok() {
            // A privileged runner can bypass these file permissions.
            return;
        }
        assert!(matches!(
            load_parameter(path.to_str().unwrap()).unwrap(),
            OutputFile::PreviewFailed { .. }
        ));

        fs::set_permissions(&directory, fs::Permissions::from_mode(0o000)).unwrap();
        let outcome = load_parameter(path.to_str().unwrap());
        fs::set_permissions(&directory, fs::Permissions::from_mode(0o700)).unwrap();
        assert!(matches!(outcome.unwrap(), OutputFile::Unavailable));
    }

    #[test]
    fn loads_only_eligible_images_within_the_preview_bound() {
        let root = tempfile::tempdir().unwrap();
        let path = root.path().join("image.png");
        std::fs::write(&path, b"\x89PNG\r\n\x1a\n").unwrap();
        let file = File::options().write(true).open(&path).unwrap();
        file.set_len(PREVIEW_MAX_BYTES).unwrap();
        match load_file(path.to_str().unwrap()).unwrap() {
            OutputFile::Image { bytes } => assert_eq!(bytes.len() as u64, PREVIEW_MAX_BYTES),
            _ => panic!("eligible image was not returned"),
        }
        file.set_len(PREVIEW_MAX_BYTES + 1).unwrap();
        assert!(matches!(
            load_file(path.to_str().unwrap()).unwrap(),
            OutputFile::PreviewIneligible
        ));
        std::fs::write(&path, b"not an image").unwrap();
        assert!(matches!(
            load_file(path.to_str().unwrap()).unwrap(),
            OutputFile::File
        ));
    }

    #[cfg(unix)]
    #[test]
    fn an_invalid_filename_is_not_a_preview_error() {
        let root = tempfile::tempdir().unwrap();
        let path = root.path().join(format!("{}.txt", "a".repeat(1024)));
        assert!(matches!(
            load_file(path.to_str().unwrap()).unwrap(),
            OutputFile::Missing
        ));
    }
}
