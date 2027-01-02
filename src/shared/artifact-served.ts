// The request a remote host makes to answer a browser that shows an artifact's frame.

import type { FrameFile } from './host-control'
import type { Locale } from './locale'

export interface ArtifactServedContract {
  // What a path of an artifact's frame asks for, escaped and with its query as a browser sends it,
  // for a paired device's remote host to answer with; null when there is no such file. A window is
  // refused, and the device never sees the answer.
  'artifacts.served': {
    params: { id: string; path: string; locale: Locale }
    result: FrameFile | null
  }
}
