import { sdk } from '../sdk'
import { configureSending } from './configureSending'
import { rebakeCredentials } from './rebakeCredentials'
import { releasePayment } from './releasePayment'
import { removeSite } from './removeSite'
import { setAdminPassword } from './setAdminPassword'
import { uploadSite } from './uploadSite'

export const actions = sdk.Actions.of()
  .addAction(setAdminPassword)
  .addAction(rebakeCredentials)
  .addAction(configureSending)
  .addAction(releasePayment)
  .addAction(uploadSite)
  .addAction(removeSite)
