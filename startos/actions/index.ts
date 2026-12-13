import { sdk } from '../sdk'
import { authorizeSending } from './authorizeSending'
import { rebakeCredentials } from './rebakeCredentials'
import { releasePayment } from './releasePayment'
import { removeSite } from './removeSite'
import { setAdminPassword } from './setAdminPassword'
import { uploadSite } from './uploadSite'

export const actions = sdk.Actions.of()
  .addAction(setAdminPassword)
  .addAction(rebakeCredentials)
  .addAction(authorizeSending)
  .addAction(releasePayment)
  .addAction(uploadSite)
  .addAction(removeSite)
