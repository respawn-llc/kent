use super::log;
use crate::attention_contract::kent::api::workflow_task::{
    self as at, attention_notification_event::Payload, AttentionNotificationEvent,
};
use crate::AttentionNotificationActivation;
use serde::{Deserialize, Serialize};
use std::{collections::HashMap, sync::LazyLock};

#[derive(Clone, Debug, Deserialize, PartialEq, Serialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct Chat {
    #[serde(rename = "projectID")]
    project_id: String,
    #[serde(rename = "sessionID")]
    pub(crate) session_id: String,
}

#[derive(Clone, Deserialize, Serialize)]
#[serde(tag = "kind", rename_all = "snake_case")]
pub(crate) enum Target {
    SessionPrompt(Chat),
    TaskDetail {
        #[serde(rename = "taskID")]
        task_id: String,
        focus: Focus,
    },
}

#[derive(Clone, Deserialize, Serialize)]
#[serde(tag = "kind", rename_all = "snake_case")]
pub(crate) enum Focus {
    Question {
        #[serde(rename = "askIDs")]
        ask_ids: Vec<String>,
    },
    Approval {
        #[serde(rename = "approvalID")]
        approval_id: String,
    },
    InterruptedCurrentNode,
}

pub(super) struct Alert {
    pub(super) id: String,
    pub(super) revision: Option<u64>,
    pub(super) title: String,
    pub(super) body: Option<String>,
    pub(super) target: Target,
    pub(super) danger: bool,
}

static COPY: LazyLock<AttentionCopy> = LazyLock::new(|| {
    serde_json::from_str(include_str!("../../../src/i18n/attentionEn.json"))
        .expect("Desktop attention translations")
});

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct AttentionCopy {
    session_ended: String,
    session_naming_failed: String,
    session_naming_failure_help: String,
    question_title: String,
    questions_title: String,
    approval_title: String,
    interrupted_current_node_title: String,
    question_fallback: String,
    approval_fallback: String,
    interrupted_current_node_fallback: String,
    interruption_reason_copy: HashMap<String, String>,
    interruption_copy: HashMap<String, String>,
}

impl TryFrom<at::AttentionNotificationTarget> for Target {
    type Error = &'static str;

    fn try_from(target: at::AttentionNotificationTarget) -> Result<Self, Self::Error> {
        use at::attention_notification_target::Target as Wire;
        use at::attention_notification_task_focus::Focus as WireFocus;
        match target.target.ok_or("Missing attention target")? {
            Wire::SessionPrompt(chat) => Ok(Self::SessionPrompt(Chat {
                project_id: chat.project_id,
                session_id: chat.session_id,
            })),
            Wire::WorkflowTask(task) => {
                let focus = match task
                    .focus
                    .into_option()
                    .and_then(|f| f.focus)
                    .ok_or("Missing Task attention focus")?
                {
                    WireFocus::Question(q) => Focus::Question { ask_ids: q.ask_ids },
                    WireFocus::Approval(a) => Focus::Approval {
                        approval_id: a.approval_id,
                    },
                    WireFocus::InterruptedCurrentNode(_) => Focus::InterruptedCurrentNode,
                };
                Ok(Self::TaskDetail {
                    task_id: task.task_id,
                    focus,
                })
            }
        }
    }
}

impl Alert {
    pub(super) fn from_event(event: AttentionNotificationEvent) -> Option<Self> {
        match event.payload? {
            Payload::Pending(pending) => Self::pending(*pending)
                .map_err(|error| log("Invalid attention alert", error))
                .ok(),
            Payload::SessionTurnEnd(end) => {
                let name = end
                    .session_name
                    .or_else(|| end.short_id.map(|id| id.to_string()))
                    .unwrap_or_else(|| end.session_id.clone());
                Some(Self {
                    id: format!("session-turn-end-{}", event.sequence),
                    revision: None,
                    title: truncate(COPY.session_ended.replace("{{name}}", &name)),
                    body: nonempty(preview(&end.assistant_content)).map(truncate),
                    target: Target::SessionPrompt(Chat {
                        project_id: end.project_id,
                        session_id: end.session_id,
                    }),
                    danger: false,
                })
            }
            Payload::SessionNamingFailure(failure) => Some(Self {
                id: format!("session-naming-{}", event.sequence),
                revision: None,
                title: COPY.session_naming_failed.clone(),
                body: Some(COPY.session_naming_failure_help.clone()),
                target: Target::SessionPrompt(Chat {
                    project_id: failure.project_id,
                    session_id: failure.session_id,
                }),
                danger: true,
            }),
            Payload::Resolved(_) => None,
        }
    }

    fn pending(pending: at::AttentionNotification) -> Result<Self, &'static str> {
        use at::attention_notification::State;
        let target = pending
            .target
            .into_option()
            .ok_or("Missing pending attention target")?;
        let short_id = match target.target.as_ref() {
            Some(at::attention_notification_target::Target::WorkflowTask(task)) => {
                task.task_short_id.clone()
            }
            _ => None,
        };
        let (title, body) = match pending.state.ok_or("Missing pending attention state")? {
            State::Question(q) => (
                if q.display_count > 1 {
                    COPY.questions_title
                        .replace("{{count}}", &q.display_count.to_string())
                } else {
                    COPY.question_title.clone()
                },
                nonempty(q.preview).unwrap_or_else(|| COPY.question_fallback.clone()),
            ),
            State::Approval(a) => approval_copy(a.message),
            State::WorkflowApproval(a) => approval_copy(a.message),
            State::InterruptedCurrentNode(state) => (
                COPY.interrupted_current_node_title.clone(),
                state
                    .message
                    .and_then(nonempty)
                    .unwrap_or_else(|| interruption_copy(state.reason.as_deref()).clone()),
            ),
        };
        Ok(Self {
            id: id_key(
                pending
                    .id
                    .as_option()
                    .ok_or("Missing pending attention ID")?,
            )?,
            revision: Some(pending.revision),
            title: short_id.map_or_else(|| title.clone(), |id| format!("{id}: {title}")),
            body: Some(body),
            target: target.try_into()?,
            danger: false,
        })
    }

    pub(super) fn activation(&self) -> AttentionNotificationActivation {
        AttentionNotificationActivation {
            id: self.id.clone(),
            target: self.target.clone(),
        }
    }

    pub(super) fn matches_prompt(&self, chat: &Chat) -> bool {
        self.revision.is_some()
            && matches!(&self.target, Target::SessionPrompt(target) if target == chat)
    }
}

pub(super) fn id_key(id: &at::AttentionNotificationID) -> Result<String, &'static str> {
    use at::AttentionNotificationKind as Kind;
    let kind = id
        .kind
        .as_known()
        .filter(|kind| *kind != Kind::Unspecified)
        .ok_or("Unknown attention ID kind")?;
    Ok(format!("{}:{}", kind as i32, id.uuid))
}

fn nonempty(value: String) -> Option<String> {
    let trimmed = value.trim();
    (!trimmed.is_empty()).then(|| trimmed.to_owned())
}

fn approval_copy(message: Option<String>) -> (String, String) {
    (
        COPY.approval_title.clone(),
        message
            .and_then(nonempty)
            .unwrap_or_else(|| COPY.approval_fallback.clone()),
    )
}

fn interruption_copy(reason: Option<&str>) -> &'static String {
    reason
        .and_then(|reason| COPY.interruption_reason_copy.get(reason.trim()))
        .map(|key| &COPY.interruption_copy[key])
        .unwrap_or(&COPY.interrupted_current_node_fallback)
}

fn preview(markdown: &str) -> String {
    use pulldown_cmark::{Event, Options, Parser, TagEnd};
    let options =
        Options::ENABLE_STRIKETHROUGH | Options::ENABLE_TABLES | Options::ENABLE_TASKLISTS;
    let clean = strip_non_html5_markup(markdown, options);
    let mut text = String::new();
    let mut has_html = false;
    for event in Parser::new_ext(clean.as_ref(), options) {
        match event {
            Event::Text(value) | Event::Code(value) => {
                for character in value.chars() {
                    match character {
                        '&' => text.push_str("&amp;"),
                        '<' => text.push_str("&lt;"),
                        '>' => text.push_str("&gt;"),
                        _ => text.push(character),
                    }
                }
            }
            Event::Html(value) | Event::InlineHtml(value) => {
                has_html = true;
                text.push_str(&value);
            }
            Event::SoftBreak | Event::HardBreak | Event::Rule => text.push(' '),
            Event::End(
                TagEnd::Paragraph
                | TagEnd::Heading(_)
                | TagEnd::BlockQuote(_)
                | TagEnd::CodeBlock
                | TagEnd::Item
                | TagEnd::TableCell
                | TagEnd::TableRow,
            ) => text.push(' '),
            _ => {}
        }
    }
    let fragment = dom_query::Document::fragment(text.as_str());
    let text = if has_html {
        fragment.select("script, style, template").remove();
        fragment.formatted_text()
    } else {
        fragment.text()
    };
    text.split_whitespace().collect::<Vec<_>>().join(" ")
}

fn strip_non_html5_markup(
    markdown: &str,
    options: pulldown_cmark::Options,
) -> std::borrow::Cow<'_, str> {
    use pulldown_cmark::{Event, Parser};
    use std::borrow::Cow;

    let source = markdown.as_bytes();
    let mut clean = String::new();
    let mut cursor = 0;
    let mut copied = 0;
    for (event, span) in Parser::new_ext(markdown, options).into_offset_iter() {
        if !matches!(event, Event::Html(_) | Event::InlineHtml(_)) {
            continue;
        }
        cursor = cursor.max(span.start);
        while cursor < span.end {
            if source[cursor] != b'<' {
                cursor += 1;
                continue;
            }
            let start = cursor;
            let rest = &source[start..];
            let declaration = rest
                .get(..9)
                .is_some_and(|head| head.eq_ignore_ascii_case(b"<!DOCTYPE"))
                && rest
                    .get(9)
                    .is_some_and(|byte| byte.is_ascii_whitespace() || *byte == b'>');
            let hidden_end = if rest.starts_with(b"<![CDATA[") {
                delimited_end(rest, 9, b"]]>")
            } else if rest.starts_with(b"<?") {
                quoted_end(rest, 2, b"?>")
            } else if declaration {
                quoted_end(rest, 9, b">")
            } else {
                cursor = if rest.starts_with(b"<!--") {
                    delimited_end(rest, 4, b"-->")
                        .map(|end| start + end)
                        .unwrap_or(source.len())
                } else if rest
                    .get(1)
                    .is_some_and(|byte| byte.is_ascii_alphabetic() || *byte == b'/')
                {
                    quoted_end(rest, 1, b">")
                        .map(|end| start + raw_text_end(rest, end).unwrap_or(end))
                        .unwrap_or(span.end)
                } else {
                    start + 1
                };
                continue;
            };
            // CommonMark can split one construct across several HTML and text
            // events. Use its original source span to consume the entire token.
            cursor = hidden_end.map(|end| start + end).unwrap_or(source.len());
            clean.push_str(&markdown[copied..start]);
            copied = cursor;
        }
    }
    if copied == 0 {
        Cow::Borrowed(markdown)
    } else {
        clean.push_str(&markdown[copied..]);
        Cow::Owned(clean)
    }
}

fn raw_text_end(source: &[u8], content: usize) -> Option<usize> {
    let name = &source[1..content - 1];
    let name = name
        .split(|byte| byte.is_ascii_whitespace() || *byte == b'/')
        .next()?;
    if ![b"script".as_slice(), b"style", b"textarea", b"title"]
        .iter()
        .any(|tag| name.eq_ignore_ascii_case(tag))
    {
        return None;
    }
    let closing = source[content..]
        .windows(2 + name.len())
        .enumerate()
        .find(|(offset, prefix)| {
            prefix.starts_with(b"</")
                && prefix[2..].eq_ignore_ascii_case(name)
                && source
                    .get(content + offset + prefix.len())
                    .is_some_and(|byte| {
                        byte.is_ascii_whitespace() || *byte == b'>' || *byte == b'/'
                    })
        })
        .map(|(offset, prefix)| content + offset + prefix.len());
    Some(
        closing
            .and_then(|start| quoted_end(source, start, b">"))
            .unwrap_or(source.len()),
    )
}

fn delimited_end(source: &[u8], start: usize, terminator: &[u8]) -> Option<usize> {
    source[start..]
        .windows(terminator.len())
        .position(|window| window == terminator)
        .map(|offset| start + offset + terminator.len())
}

fn quoted_end(source: &[u8], start: usize, terminator: &[u8]) -> Option<usize> {
    let mut quote = None;
    for (offset, byte) in source.iter().copied().enumerate().skip(start) {
        match quote {
            Some(open) if byte == open => quote = None,
            Some(_) => {}
            None if matches!(byte, b'\'' | b'"') => quote = Some(byte),
            None if source[offset..].starts_with(terminator) => {
                return Some(offset + terminator.len())
            }
            None => {}
        }
    }
    None
}

fn truncate(value: String) -> String {
    let mut chars = value.char_indices();
    let boundary = chars.nth(77).map(|(index, _)| index);
    match boundary {
        Some(index) if chars.nth(2).is_some() => format!("{}...", &value[..index]),
        _ => value,
    }
}
