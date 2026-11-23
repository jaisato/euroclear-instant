/**
 * Runtime information about the console, resolved from environment
 * variables so the same image runs locally, in CI and in production.
 */
export type ServiceInfo = {
  service: string;
  version: string;
  environment: string;
  apiBaseUrl: string;
};

export const SERVICE_NAME = "console";
const DEFAULTS = {
  version: "dev",
  environment: "local",
  apiBaseUrl: "http://localhost:8080",
} as const;

type Env = Readonly<Record<string, string | undefined>>;

function valueOr(value: string | undefined, fallback: string): string {
  const trimmed = value?.trim();
  return trimmed ? trimmed : fallback;
}

export function getServiceInfo(env: Env = process.env): ServiceInfo {
  return {
    service: SERVICE_NAME,
    version: valueOr(env.APP_VERSION, DEFAULTS.version),
    environment: valueOr(env.APP_ENV, DEFAULTS.environment),
    apiBaseUrl: valueOr(env.PAYMENTS_API_URL, DEFAULTS.apiBaseUrl).replace(/\/+$/, ""),
  };
}
