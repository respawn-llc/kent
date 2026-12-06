use std::fs::{self, File};
use std::io::{BufReader, Read};
use std::path::{Path, PathBuf};

const PREVIEW_MAX_BYTES: u64 = 20 * 1024 * 1024;

#[derive(serde::Deserialize)]
#[serde(untagged, deny_unknown_fields)]
pub enum OutputFileTarget {
    Path {
        path: String,
        #[serde(rename = "basePath")]
        base_path: Option<String>,
    },
    ExactPath {
        #[serde(rename = "exactPath")]
        path: String,
    },
    FileUrl {
        #[serde(rename = "fileUrl")]
        file_url: tauri::Url,
    },
}

impl OutputFileTarget {
    pub fn resolve(&self) -> Result<Option<PathBuf>, String> {
        match self {
            Self::FileUrl { file_url } => {
                if file_url.scheme() != "file"
                    || file_url.host_str().is_some()
                    || file_url.query().is_some()
                    || file_url.fragment().is_some()
                {
                    return Err(
                        "Expected a local file URL without a query or fragment.".to_string()
                    );
                }
                Ok(file_url.to_file_path().ok())
            }
            Self::Path { path, base_path } => {
                super::resolve_user_file_path(path, base_path.as_deref().unwrap_or("")).map(Some)
            }
            Self::ExactPath { path } => {
                if let Some(relative) = path.strip_prefix("~/") {
                    let relative = Path::new(relative);
                    if relative.components().next().is_some_and(|part| {
                        matches!(
                            part,
                            std::path::Component::Prefix(_) | std::path::Component::RootDir
                        )
                    }) {
                        return Ok(None);
                    }
                    return super::home_dir().map(|home| Some(home.join(relative)));
                }
                let path = PathBuf::from(path);
                Ok(path.is_absolute().then_some(path))
            }
        }
    }
}

#[derive(serde::Serialize)]
#[serde(tag = "kind", rename_all = "snake_case")]
pub enum OutputFile {
    Unavailable,
    Missing,
    File,
    PreviewIneligible,
    Image { bytes: Vec<u8> },
}

#[tauri::command]
pub async fn load_output_file(target: OutputFileTarget) -> Result<tauri::ipc::Response, String> {
    let file = tauri::async_runtime::spawn_blocking(move || load_target(&target))
        .await
        .map_err(|error| format!("Output file load failed: {error}"))??;
    match file {
        OutputFile::Image { bytes } => Ok(tauri::ipc::Response::new(bytes)),
        outcome => serde_json::to_string(&outcome)
            .map(tauri::ipc::Response::new)
            .map_err(|error| format!("Encode output file outcome failed: {error}")),
    }
}

fn load_target(target: &OutputFileTarget) -> Result<OutputFile, String> {
    let Some(resolved) = target.resolve()? else {
        return Ok(OutputFile::Unavailable);
    };
    match fs::metadata(&resolved) {
        Ok(metadata) if !metadata.is_file() => return Ok(OutputFile::Missing),
        Ok(_) => {}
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
    let file =
        File::open(&resolved).map_err(|error| format!("Open output file failed: {error}"))?;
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
        let target = OutputFileTarget::ExactPath {
            path: format!("~/{name}"),
        };
        assert_eq!(
            target.resolve().unwrap(),
            Some(super::super::home_dir().unwrap().join(name))
        );
    }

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
        load_target(&OutputFileTarget::ExactPath {
            path: path.to_string(),
        })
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
        let target = OutputFileTarget::FileUrl {
            file_url: tauri::Url::from_file_path(&path).unwrap(),
        };
        assert_eq!(target.resolve().unwrap(), Some(path));
        assert!(matches!(
            load_target(&target).unwrap(),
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
        let target = OutputFileTarget::FileUrl {
            file_url: tauri::Url::parse("file:///C:/work/a%2520%23%3F.png").unwrap(),
        };
        assert_eq!(
            target.resolve().unwrap(),
            Some(PathBuf::from(r"C:\work\a%20#?.png"))
        );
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
            OutputFile::Missing
        ));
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
