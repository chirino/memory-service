import { code } from "@streamdown/code";
import { Streamdown, type StreamdownProps } from "streamdown";

const plugins = { code };
const linkSafety = { enabled: false };

/** Renders Markdown with highlighted code blocks. Links open directly, without a confirmation dialog. */
export function Markdown(props: StreamdownProps) {
  return <Streamdown plugins={plugins} linkSafety={linkSafety} {...props} />;
}
