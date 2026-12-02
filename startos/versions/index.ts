import { VersionGraph } from '@start9labs/start-sdk'
import { current } from './current'
import { v_0_1_1_0 } from './v0.1.1_0'
import { v_0_1_2_0 } from './v0.1.2_0'

export const versionGraph = VersionGraph.of({
  current,
  other: [v_0_1_2_0, v_0_1_1_0],
})
