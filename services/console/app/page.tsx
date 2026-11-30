import { ConsoleShell, type PublicServiceInfo } from "@/components/ConsoleShell";
import { getServiceInfo } from "@/lib/config";

export const dynamic = "force-dynamic";

export default function HomePage() {
  const { environment, version } = getServiceInfo();
  const publicInfo: PublicServiceInfo = { environment, version };
  return <ConsoleShell info={publicInfo} />;
}
