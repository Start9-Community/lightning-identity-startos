import { VersionInfo } from '@start9labs/start-sdk'
import { i18n } from '../i18n'
import { readSharedSites } from '../sharedSites'

export const current = VersionInfo.of({
  version: '0.2.1:0',
  releaseNotes: {
    en_US: `A domain's website can now be a folder on a StartOS shared volume.

**Features**

- Give the service access to a volume under Shared Volumes in StartOS (read-only is enough), then choose it in Configure Sites. The folder is read where it is, so a change shows on the next visit with nothing to upload. Nothing on the volume is ever changed.
- A Sites on shared volumes health check says which folder each such domain serves, or what is missing.

**Changes**

- Upload Site and Remove Site are now one action, Configure Sites. Choose a domain and what it shows: the default page, uploaded files, or a shared volume. Choosing Default page is what Remove Site did.
- While a site is on a shared volume, the service restarts when that volume becomes unavailable and when it returns.
- Symbolic links inside site folders are not served. Use regular files and directories.
- Before downgrading, choose Default page or Uploaded files for every shared-volume site. Older versions do not honor the shared-volume choice.`,
    es_ES: `El sitio web de un dominio puede ser ahora una carpeta de un volumen compartido de StartOS.

**Novedades**

- Dé al servicio acceso a un volumen en Volúmenes compartidos de StartOS (basta con solo lectura) y elíjalo en Configurar sitios. La carpeta se lee donde está, así que un cambio se ve en la siguiente visita sin subir nada. Nunca se cambia nada en el volumen.
- Una comprobación de estado Sitios en volúmenes compartidos indica qué carpeta sirve cada uno de esos dominios, o qué falta.

**Cambios**

- Subir sitio y Eliminar sitio son ahora una sola acción, Configurar sitios. Elija un dominio y qué muestra: la página predeterminada, archivos subidos o un volumen compartido. Elegir Página predeterminada es lo que hacía Eliminar sitio.
- Mientras un sitio esté en un volumen compartido, el servicio se reinicia cuando ese volumen deja de estar disponible y cuando vuelve.
- No se sirven enlaces simbólicos dentro de las carpetas de los sitios. Use archivos y directorios normales.
- Antes de volver a una versión anterior, elija Página predeterminada o Archivos subidos para cada sitio de un volumen compartido. Las versiones anteriores no respetan la selección del volumen compartido.`,
    de_DE: `Die Website einer Domain kann jetzt ein Ordner auf einem freigegebenen StartOS-Volume sein.

**Neu**

- Geben Sie dem Dienst unter Freigegebene Volumes in StartOS Zugriff auf ein Volume (Lesezugriff genügt) und wählen Sie es dann unter Websites konfigurieren aus. Der Ordner wird dort gelesen, wo er liegt; eine Änderung ist beim nächsten Besuch sichtbar, ohne etwas hochzuladen. Auf dem Volume wird nie etwas geändert.
- Eine Zustandsprüfung Websites auf freigegebenen Volumes zeigt, welchen Ordner jede dieser Domains bereitstellt oder was fehlt.

**Änderungen**

- Website hochladen und Website entfernen sind jetzt eine einzige Aktion, Websites konfigurieren. Wählen Sie eine Domain und was sie zeigt: die Standardseite, hochgeladene Dateien oder ein freigegebenes Volume. Die Auswahl Standardseite entspricht dem bisherigen Website entfernen.
- Solange eine Website auf einem freigegebenen Volume liegt, startet der Dienst neu, wenn dieses Volume nicht mehr verfügbar ist und wenn es zurückkehrt.
- Symbolische Links in Website-Ordnern werden nicht bereitgestellt. Verwenden Sie reguläre Dateien und Verzeichnisse.
- Wählen Sie vor einem Downgrade für jede Website auf einem freigegebenen Volume die Standardseite oder hochgeladene Dateien. Ältere Versionen berücksichtigen die Auswahl des freigegebenen Volumes nicht.`,
    pl_PL: `Witryną domeny może być teraz folder na woluminie współdzielonym StartOS.

**Nowości**

- Należy przyznać usłudze dostęp do woluminu w sekcji Woluminy współdzielone w StartOS (wystarczy tylko do odczytu), a następnie wybrać go w akcji Konfiguruj witryny. Folder jest odczytywany tam, gdzie się znajduje, więc zmiana jest widoczna przy następnej wizycie, bez przesyłania czegokolwiek. Na woluminie nigdy nic nie jest zmieniane.
- Kontrola stanu Witryny na woluminach współdzielonych informuje, który folder udostępnia każda z takich domen lub czego brakuje.

**Zmiany**

- Prześlij witrynę i Usuń witrynę to teraz jedna akcja, Konfiguruj witryny. Należy wybrać domenę i to, co ona pokazuje: stronę domyślną, przesłane pliki lub wolumin współdzielony. Wybranie opcji Strona domyślna odpowiada dawnej akcji Usuń witrynę.
- Dopóki witryna znajduje się na woluminie współdzielonym, usługa uruchamia się ponownie, gdy ten wolumin staje się niedostępny i gdy wraca.
- Dowiązania symboliczne wewnątrz folderów witryn nie są udostępniane. Używaj zwykłych plików i katalogów.
- Przed powrotem do starszej wersji wybierz Stronę domyślną lub Przesłane pliki dla każdej witryny na woluminie współdzielonym. Starsze wersje nie uwzględniają wyboru woluminu współdzielonego.`,
    fr_FR: `Le site web d'un domaine peut désormais être un dossier d'un volume partagé StartOS.

**Nouveautés**

- Donnez au service l'accès à un volume dans Volumes partagés de StartOS (la lecture seule suffit), puis choisissez-le dans Configurer les sites. Le dossier est lu là où il se trouve : une modification est visible à la visite suivante, sans rien téléverser. Rien n'est jamais modifié sur le volume.
- Une vérification d'état Sites sur des volumes partagés indique quel dossier sert chacun de ces domaines, ou ce qui manque.

**Changements**

- Téléverser le site et Supprimer le site ne font plus qu'une action, Configurer les sites. Choisissez un domaine et ce qu'il affiche : la page par défaut, des fichiers téléversés ou un volume partagé. Choisir Page par défaut fait ce que faisait Supprimer le site.
- Tant qu'un site se trouve sur un volume partagé, le service redémarre lorsque ce volume devient indisponible et lorsqu'il revient.
- Les liens symboliques dans les dossiers des sites ne sont pas servis. Utilisez des fichiers ordinaires et des répertoires.
- Avant de revenir à une version antérieure, choisissez Page par défaut ou Fichiers téléversés pour chaque site sur un volume partagé. Les versions précédentes ne tiennent pas compte du choix du volume partagé.`,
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
