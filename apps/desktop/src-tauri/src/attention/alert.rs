use super::log;
use crate::attention_contract::kent::api::workflow_task::{
    self as at, attention_notification_event::Payload, attention_notification_id::Value as IDValue,
    AttentionNotificationEvent,
};
use crate::AttentionNotificationActivation;
use serde::{Deserialize, Serialize};
use std::sync::LazyLock;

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
    SessionPrompt {
        #[serde(flatten)]
        chat: Chat,
        #[serde(skip_deserializing, skip_serializing_if = "Option::is_none")]
        action: Option<SessionNotificationAction>,
    },
    TaskDetail {
        #[serde(rename = "taskID")]
        task_id: String,
        focus: Focus,
    },
}

#[derive(Clone, Serialize)]
#[serde(tag = "kind", rename_all = "snake_case")]
pub(crate) enum SessionNotificationAction {
    Latest,
    FocusPrompt {
        #[serde(rename = "toolCallID")]
        tool_call_id: String,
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
    question_batch_notification_id: Option<String>,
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
    question_batch_description: String,
    approval_title: String,
    question_fallback: String,
    approval_fallback: String,
    task_title: String,
    transition_approval: String,
    transition_unavailable: String,
    parallel_approval: String,
    file_approval: String,
    files_approval: String,
    task_interrupted: String,
}

impl Target {
    pub(crate) fn latest(chat: Chat) -> Self {
        Self::SessionPrompt {
            chat,
            action: cfg!(target_os = "macos").then_some(SessionNotificationAction::Latest),
        }
    }

    fn pending(
        target: at::AttentionNotificationTarget,
        id: &at::AttentionNotificationID,
    ) -> Result<Self, &'static str> {
        use at::attention_notification_target::Target as Wire;
        use at::attention_notification_task_focus::Focus as WireFocus;
        match target.target.ok_or("Missing attention target")? {
            Wire::SessionPrompt(chat) => {
                use at::AttentionNotificationKind as Kind;
                if !matches!(
                    id.kind.as_known(),
                    Some(Kind::Question | Kind::Approval | Kind::SessionQuestionBatch)
                ) {
                    return Err("Invalid Session prompt notification kind");
                }
                Ok(Self::SessionPrompt {
                    chat: Chat {
                        project_id: chat.project_id,
                        session_id: chat.session_id,
                    },
                    action: match &id.value {
                        Some(IDValue::Uuid(uuid)) if cfg!(target_os = "macos") => {
                            Some(SessionNotificationAction::FocusPrompt {
                                tool_call_id: uuid.clone(),
                            })
                        }
                        _ => None,
                    },
                })
            }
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
                    question_batch_notification_id: None,
                    title: truncate(COPY.session_ended.replace("{{name}}", &name)),
                    body: nonempty(preview(&end.assistant_content)).map(truncate),
                    target: Target::latest(Chat {
                        project_id: end.project_id,
                        session_id: end.session_id,
                    }),
                    danger: false,
                })
            }
            Payload::SessionNamingFailure(failure) => Some(Self {
                id: format!("session-naming-{}", event.sequence),
                revision: None,
                question_batch_notification_id: None,
                title: COPY.session_naming_failed.clone(),
                body: Some(COPY.session_naming_failure_help.clone()),
                target: Target::latest(Chat {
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
        use at::attention_notification_target::Target as WireTarget;
        let target = pending
            .target
            .into_option()
            .ok_or("Missing pending attention target")?;
        let task = match target.target.as_ref() {
            Some(WireTarget::WorkflowTask(task)) => Some(task),
            _ => None,
        };
        let id = pending
            .id
            .as_option()
            .ok_or("Missing pending attention ID")?;
        let question_batch_notification_id = match &id.value {
            Some(IDValue::BatchUuid(uuid)) => Some(uuid.clone()),
            _ => None,
        };
        let (other_title, body) = match pending.state.ok_or("Missing pending attention state")? {
            State::Question(q) => {
                let title = task.is_none().then(|| COPY.question_title.clone());
                let body = match q.access_file_count {
                    Some(count) => file_approval(
                        usize::try_from(count).map_err(|_| "Invalid approval file count")?,
                    )?,
                    None => {
                        let preview =
                            nonempty(q.preview).unwrap_or_else(|| COPY.question_fallback.clone());
                        if question_batch_notification_id.is_some() {
                            interpolate(
                                &COPY.question_batch_description,
                                &[
                                    ("count", &q.display_count.to_string()),
                                    ("preview", &preview),
                                ],
                            )
                        } else {
                            preview
                        }
                    }
                };
                (title, body)
            }
            State::Approval(a) if !a.access_targets.is_empty() => {
                let Some(WireTarget::SessionPrompt(session)) = target.target.as_ref() else {
                    return Err("Missing Session target for file approval");
                };
                let title = session
                    .short_id
                    .map_or_else(|| session.session_id.clone(), |id| id.to_string());
                (Some(title), file_approval(a.access_targets.len())?)
            }
            State::Approval(a) => (
                Some(COPY.approval_title.clone()),
                a.message
                    .and_then(nonempty)
                    .unwrap_or_else(|| COPY.approval_fallback.clone()),
            ),
            State::WorkflowApproval(a) => (None, workflow_approval(&a)),
            State::InterruptedCurrentNode(_) => {
                let task = task.ok_or("Missing Task target for interruption")?;
                (
                    None,
                    COPY.task_interrupted
                        .replace("{{shortID}}", task_short_id(task)),
                )
            }
        };
        let title = match task {
            Some(task) => task_title(task),
            None => other_title.ok_or("Missing Task target for pending attention")?,
        };
        Ok(Self {
            id: id_key(id)?,
            revision: Some(pending.revision),
            question_batch_notification_id,
            title,
            body: Some(body),
            target: Target::pending(target, id)?,
            danger: false,
        })
    }

    pub(super) fn activation(&self, surface: &super::Surface) -> AttentionNotificationActivation {
        let mut target = self.target.clone();
        if let (super::Surface::Toast(..), Target::SessionPrompt { action, .. }) =
            (surface, &mut target)
        {
            *action = None;
        }
        AttentionNotificationActivation {
            id: self.id.clone(),
            target,
            question_batch_notification_id: self.question_batch_notification_id.clone(),
        }
    }

    pub(super) fn matches_prompt(&self, chat: &Chat) -> bool {
        self.revision.is_some()
            && matches!(&self.target, Target::SessionPrompt { chat: target, .. } if target == chat)
    }
}

pub(super) fn id_key(id: &at::AttentionNotificationID) -> Result<String, &'static str> {
    use at::AttentionNotificationKind as Kind;
    let kind = id
        .kind
        .as_known()
        .filter(|kind| *kind != Kind::Unspecified)
        .ok_or("Unknown attention ID kind")?;
    let value = match id.value.as_ref().ok_or("Missing attention ID value")? {
        IDValue::Uuid(value) | IDValue::BatchUuid(value) => value,
    };
    Ok(format!("{}:{}", kind as i32, value))
}

fn nonempty(value: String) -> Option<String> {
    let trimmed = value.trim();
    (!trimmed.is_empty()).then(|| trimmed.to_owned())
}

fn task_short_id(task: &at::WorkflowTaskAttentionTarget) -> &str {
    task.task_short_id.as_deref().unwrap_or(&task.task_id)
}

fn task_title(task: &at::WorkflowTaskAttentionTarget) -> String {
    let short_id = task_short_id(task);
    match task.task_title.as_deref() {
        Some(title) => interpolate(&COPY.task_title, &[("shortID", short_id), ("title", title)]),
        None => short_id.to_owned(),
    }
}

fn file_approval(count: usize) -> Result<String, &'static str> {
    match count {
        0 => Err("Missing approval file count"),
        1 => Ok(COPY.file_approval.clone()),
        _ => Ok(COPY
            .files_approval
            .replace("{{fileCount}}", &count.to_string())),
    }
}

fn workflow_approval(approval: &at::WorkflowApprovalState) -> String {
    let source = approval.source_node_name.as_str();
    let Some((first, rest)) = approval.target_node_names.split_first() else {
        return COPY.transition_unavailable.replace("{{source}}", source);
    };
    if rest.is_empty() {
        interpolate(
            &COPY.transition_approval,
            &[("source", source), ("target", first)],
        )
    } else {
        interpolate(
            &COPY.parallel_approval,
            &[
                ("source", source),
                ("target", first),
                ("remaining", &rest.len().to_string()),
            ],
        )
    }
}

fn interpolate(mut template: &str, values: &[(&str, &str)]) -> String {
    let mut result = String::new();
    while let Some((leading, (key, suffix))) = template
        .split_once("{{")
        .and_then(|(leading, tail)| tail.split_once("}}").map(|token| (leading, token)))
    {
        let value = values
            .iter()
            .find_map(|(name, value)| (*name == key).then_some(*value));
        result.push_str(leading);
        result.push_str(value.expect("Known Desktop attention translation placeholder"));
        template = suffix;
    }
    result.push_str(template);
    result
}

fn preview(markdown: &str) -> String {
    use pulldown_cmark::{Event, Options, Parser, TagEnd};
    let options =
        Options::ENABLE_STRIKETHROUGH | Options::ENABLE_TABLES | Options::ENABLE_TASKLISTS;
    let mut text = String::new();
    let mut has_html = false;
    for event in Parser::new_ext(markdown, options) {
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

fn truncate(value: String) -> String {
    let mut chars = value.char_indices();
    let boundary = chars.nth(77).map(|(index, _)| index);
    match boundary {
        Some(index) if chars.nth(2).is_some() => format!("{}...", &value[..index]),
        _ => value,
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::attention_contract::kent::api::{
        attention::{ApprovalState, QuestionState},
        prompt::FileAccessTarget,
    };
    use at::{
        attention_notification::State, attention_notification_target::Target as WireTarget,
        attention_notification_task_focus::Focus as WireFocus,
    };

    fn pending_alert(
        kind: at::AttentionNotificationKind,
        target: WireTarget,
        state: State,
    ) -> Alert {
        Alert::from_event(AttentionNotificationEvent {
            payload: Some(Payload::Pending(Box::new(at::AttentionNotification {
                id: at::AttentionNotificationID {
                    kind: kind.into(),
                    value: Some(IDValue::Uuid("notification-id".into())),
                    ..Default::default()
                }
                .into(),
                target: at::AttentionNotificationTarget {
                    target: Some(target),
                    ..Default::default()
                }
                .into(),
                state: Some(state),
                revision: 1,
                ..Default::default()
            }))),
            ..Default::default()
        })
        .unwrap()
    }

    fn task_target(short_id: &str, title: &str, focus: WireFocus) -> WireTarget {
        at::WorkflowTaskAttentionTarget {
            task_id: "task-id".into(),
            task_short_id: Some(short_id.into()),
            task_title: Some(title.into()),
            focus: at::AttentionNotificationTaskFocus {
                focus: Some(focus),
                ..Default::default()
            }
            .into(),
            ..Default::default()
        }
        .into()
    }

    #[test]
    fn task_question_identifies_the_task_and_preserves_the_preview() {
        let task_id = "KENT-859";
        let task_title = "Review workspace changes";
        let question = "Which files should I keep?";
        let alert = pending_alert(
            at::AttentionNotificationKind::Question,
            task_target(
                task_id,
                task_title,
                at::QuestionFocus {
                    ask_ids: vec!["ask-id".into()],
                    ..Default::default()
                }
                .into(),
            ),
            QuestionState {
                display_count: 1,
                preview: question.into(),
                ..Default::default()
            }
            .into(),
        );
        assert_eq!(alert.title, format!("{task_id} {task_title}"));
        assert_eq!(alert.body.as_deref(), Some(question));
    }

    #[test]
    fn parallel_approval_shows_the_first_target_and_counts_the_rest() {
        let source = "Implementation {{target}}";
        let targets = ["Code Review", "Integration Tests", "Security Review"];
        let alert = pending_alert(
            at::AttentionNotificationKind::WorkflowApproval,
            task_target(
                "KENT-859",
                "Review workspace changes",
                at::ApprovalFocus {
                    approval_id: "approval-id".into(),
                    ..Default::default()
                }
                .into(),
            ),
            at::WorkflowApprovalState {
                source_node_name: source.into(),
                target_node_names: targets.map(str::to_owned).to_vec(),
                ..Default::default()
            }
            .into(),
        );
        let expected = COPY
            .parallel_approval
            .replace("{{target}}", targets[0])
            .replace("{{remaining}}", &(targets.len() - 1).to_string())
            .replace("{{source}}", source);
        assert_eq!(alert.body.as_deref(), Some(expected.as_str()));
    }

    #[test]
    fn standalone_file_approval_uses_the_session_short_id_and_file_count() {
        let short_id = 42;
        let files = ["/tmp/first", "/tmp/second"];
        let alert = pending_alert(
            at::AttentionNotificationKind::Approval,
            at::SessionPromptAttentionTarget {
                session_id: "3cfd446e-3747-4073-a06c-17fe9e26f014".into(),
                project_id: "project".into(),
                short_id: Some(short_id),
                ..Default::default()
            }
            .into(),
            ApprovalState {
                access_targets: files
                    .iter()
                    .map(|path| FileAccessTarget {
                        requested_path: (*path).into(),
                        resolved_path: (*path).into(),
                        ..Default::default()
                    })
                    .collect(),
                ..Default::default()
            }
            .into(),
        );
        let expected = COPY
            .files_approval
            .replace("{{fileCount}}", &files.len().to_string());
        assert_eq!(alert.title, short_id.to_string());
        assert_eq!(alert.body.as_deref(), Some(expected.as_str()));
    }
}
