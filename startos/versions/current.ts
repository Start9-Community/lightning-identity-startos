import { VersionInfo } from '@start9labs/start-sdk'
import { i18n } from '../i18n'
import { readSharedSites } from '../sharedSites'

export const current = VersionInfo.of({
  version: '0.2.1:1',
  releaseNotes: {
    en_US:
      'Backups now include every file of an uploaded site, .tmp files and folders named credentials, run or upload among them. If an uploaded site has any of these, create a new backup after updating.',
    es_ES:
      'Las copias de seguridad incluyen ahora todos los archivos de un sitio subido, también los archivos .tmp y las carpetas llamadas credentials, run o upload. Si un sitio subido tiene alguno de ellos, cree una copia de seguridad nueva después de actualizar.',
    de_DE:
      'Backups enthalten jetzt alle Dateien einer hochgeladenen Website, auch .tmp-Dateien und Ordner namens credentials, run oder upload. Wenn eine hochgeladene Website solche Dateien oder Ordner enthält, erstellen Sie nach dem Update ein neues Backup.',
    pl_PL:
      'Kopie zapasowe obejmują teraz wszystkie pliki przesłanej witryny, także pliki .tmp i foldery o nazwach credentials, run lub upload. Jeśli przesłana witryna zawiera takie pliki lub foldery, po aktualizacji należy utworzyć nową kopię zapasową.',
    fr_FR:
      'Les sauvegardes incluent désormais tous les fichiers d\'un site téléversé, y compris les fichiers .tmp et les dossiers nommés credentials, run ou upload. Si un site téléversé en contient, créez une nouvelle sauvegarde après la mise à jour.',
  },
  migrations: {
    up: async () => {},
    down: async () => {
      // Older versions may republish a retained upload without an explicit choice.
      if ((await readSharedSites()).length > 0)
        throw new Error(
          i18n(
            'Before downgrading, choose Default page or Uploaded files for every shared-volume site in Configure Sites.',
          ),
        )
    },
  },
})
