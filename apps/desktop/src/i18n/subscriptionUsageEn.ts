import { openCodeEnglish } from "./openCodeEn";

export const subscriptionUsageEnglish = {
  title: "Subscription usage",
  remaining: "{{percent}}% left",
  consumed: "{{percent}}% used",
  additional: "Additional · {{duration}}",
  breakdown: "Build {{build}}% · Chat {{chat}}%",
  reset: "Resets in {{duration}}",
  fiveHours: "5 hours",
  week: "Week",
  month: "Month",
  goTemporarilyUnavailable: "OpenCode Go usage is temporarily unavailable. Retry to check the quotas.",
  openCode: openCodeEnglish,
  errors: {
    binding: "Could not find the Provider Connection for this Session.",
    auth: "Could not verify access. Check the Provider Connection.",
    quota: "Could not load subscription usage.",
  },
};
