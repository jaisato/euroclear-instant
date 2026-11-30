/**
 * Runtime information about the console, resolved from environment
 * variables so the same image runs locally, in CI and in production.
 * Upstream base URLs stay strictly server-side and are never serialized to the browser.
 */
export type ServiceInfo = {
  service: string;
  version: string;
  environment: string;
  apiBaseUrl: string;
  bankSimulatorUrl: string;
  reconApiUrl: string;
};

export const SERVICE_NAME = "console";
const DEFAULTS = {
  version: "dev",
  environment: "local",
  apiBaseUrl: "http://localhost:8080",
  bankSimulatorUrl: "http://localhost:28082",
  reconApiUrl: "http://localhost:28086",
} as const;

type Env = Readonly<Record<string, string | undefined>>;

function valueOr(value: string | undefined, fallback: string): string {
  const trimmed = value?.trim();
  return trimmed ? trimmed : fallback;
}

function stripTrailingSlashes(url: string): string {
  return url.replace(/\/+$/, "");
}

export function getServiceInfo(env: Env = process.env): ServiceInfo {
  return {
    service: SERVICE_NAME,
    version: valueOr(env.APP_VERSION, DEFAULTS.version),
    environment: valueOr(env.APP_ENV, DEFAULTS.environment),
    apiBaseUrl: stripTrailingSlashes(valueOr(env.PAYMENTS_API_URL, DEFAULTS.apiBaseUrl)),
    bankSimulatorUrl: stripTrailingSlashes(
      valueOr(env.BANK_SIMULATOR_URL, DEFAULTS.bankSimulatorUrl),
    ),
    reconApiUrl: stripTrailingSlashes(valueOr(env.RECON_API_URL, DEFAULTS.reconApiUrl)),
  };
}
