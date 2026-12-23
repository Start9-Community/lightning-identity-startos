import { sdk } from '../sdk'
import { configureSending } from './configureSending'
import { configureSites } from './configureSites'
import { rebakeCredentials } from './rebakeCredentials'
import { releasePayment } from './releasePayment'
import { setAdminPassword } from './setAdminPassword'

export const actions = sdk.Actions.of()
  .addAction(setAdminPassword)
  .addAction(rebakeCredentials)
  .addAction(configureSending)
  .addAction(releasePayment)
  .addAction(configureSites)
