import { chatToolRowsEnglish } from "./chatToolRowsEn";
import { chatWorktreeEnglish } from "./chatWorktreeEn";

const chatPickerEnglish = {
  position: "{{current}} of {{count}}",
  previous: "Previous question",
  next: "Next question",
  decline: "Decline to answer (Ctrl+D)",
  declined: "This prompt has already been declined.",
  sendingFailed: "Sending failed",
  sendingFailedBody: "Your answers are still here. Review them and submit again.",
  transcriptShortcut: "F6: Switch focus between the answer and conversation controls",
};

export const chatEnglish = {
  openingFailed: "Chat could not be loaded. Retry the failed read or go back.",
  history: {
    conversationOnly: "Conversation only",
    options: "Conversation details",
    comments: "Agent comments",
    reasoning: "Reasoning",
    tools: "Tools and results",
    questions: "Questions and answers",
    errors: "Errors",
    events: "Other events",
  },
  tail: {
    jump: "Jump to latest",
    failed: "Could not load transcript",
  },
  newChat: "New Chat",
  newSessionTitle: "New session",
  workspace: "Choose workspace",
  defaultWorkspaceMissing: "The Project default workspace is unavailable.",
  worktreeSessionRequired: "Create a Session before using Worktree commands.",
  picker: chatPickerEnglish,
  worktree: chatWorktreeEnglish,
  toolRows: chatToolRowsEnglish,
};
