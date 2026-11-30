import { actions } from '../actions'
import { restoreInit } from '../backups'
import { dependencies } from '../dependencies'
import { setInterfaces } from '../interfaces'
import { manifest } from '../manifest'
import { sdk } from '../sdk'
import { versionGraph } from '../versions'
import { watchPassword } from './watchPassword'

export const init = sdk.setupInit(
  restoreInit,
  versionGraph,
  setInterfaces,
  actions,
  dependencies,
  watchPassword,
  // There used to be a Set Primary Domain action with a Required task. No
  // domain is primary any more (domains.ts), so an installation that still
  // has that task open is rid of it here; a task for an action that no
  // longer exists could never be completed.
  sdk.setupOnInit(async (effects) => {
    await effects.action.clearTasks({
      only: [`${manifest.id}:set-primary-domain`],
    })
  }),
)

export const uninit = sdk.setupUninit(versionGraph)
