export const processesEnglish = {
  activeCount_one: "{{count}} shell",
  activeCount_other: "{{count}} shells",
  projectTitle: "Project processes",
  title: "Processes",
  loadFailed: "Processes could not be loaded",
  observationFailed: "Kent could not connect to live process updates.",
  observationEnded: "Live process updates ended.",
  observationGap: "Kent missed some live process updates. Retry to load the current process list.",
  observationProjectMissing: "The Project for these processes no longer exists.",
  observationProjectUnavailable: "The Project for these processes is unavailable.",
  emptyTitle: "No background processes",
  emptyBody: "Background processes will appear here.",
  terminate: "Terminate {{id}}",
  terminateFailed: "Could not complete the Terminate request",
  terminateDeadline:
    "The server did not reply to Terminate in time. Check the process in this list before sending another Terminate request.",
  stopping: "Stopping",
} as const;
