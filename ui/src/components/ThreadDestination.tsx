import { useQuery } from "@tanstack/react-query";
import { createContext, useContext, type MouseEventHandler, type ReactNode } from "react";
import { clients } from "../api";
import { openD7Thread, threadAddress } from "../lib/threadLinks";
import { T3Mark } from "./T3Mark";

export const ActiveD7Link = createContext("");

interface Destination {
  name: string;
  url?: string;
  mark: ReactNode;
  onClick?: MouseEventHandler<HTMLAnchorElement>;
}
interface Props {
  id: string;
  url?: string;
  children: (destination: Destination) => ReactNode;
}

function stored(url: string | undefined, id: string) {
  const address = threadAddress(url);
  return address?.id === id ? address : { d7: false, env: "" };
}

const d7 = { onClick: openD7Thread, name: "D7", mark: <span className="font-mono font-semibold text-primary">D7</span> };
const legacy = { name: "T3 Code", mark: <T3Mark /> };

export function ThreadDestination(props: Props) {
  const link = useContext(ActiveD7Link);
  if (link) return <LinkedThread {...props} link={link} />;
  return props.children({ ...(stored(props.url, props.id).d7 ? d7 : legacy), url: props.url });
}

function LinkedThread({ link, id, url, children }: Props & { link: string }) {
  const hint = stored(url, id);
  const { data } = useQuery({
    queryKey: ["d7-thread", link, id, hint.env],
    queryFn: () => clients.cluster.resolveD7Thread({ threadId: id, environmentId: hint.env }),
    staleTime: 60_000,
    refetchOnWindowFocus: true,
    retry: false,
  });
  if (data?.provider === "d7") return children({ ...d7, url: data.url });
  if (data?.provider === "legacy" && !hint.d7) return children({ ...legacy, url });
  return children({ name: "Unresolved", mark: null });
}
