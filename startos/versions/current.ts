import { VersionInfo } from '@start9labs/start-sdk'

export const current = VersionInfo.of({
  version: '0.2.0:1',
  releaseNotes: {
    en_US: `Maintenance release with no user-visible changes since 0.2.0:0. The notes of 0.2.0:0 follow, for anyone updating from an earlier version.

Payments are now made by the guard itself, which closes a security issue reported privately by dritzps. Updating is recommended if sending is authorized. Your caps and settings carry over.

**Before and after updating**

- Update when no payment is pending.
- If one was pending, it may stay pending afterwards. The Admin UI then names it on the dashboard and lists it on the System page with its payment hash. Run the Release Payment action with that hash to settle it.
- Do not downgrade to an earlier version while a payment is in flight: earlier versions do not know of it.
- After a downgrade to an earlier version, sending stays off until you run Authorize Sending again. That version's form opens on its own defaults, so enter your caps again.
- The 0.1.6:0 notes said a balance below zero means an identity sent more than it held, however such a balance could also be caused by a manual debit. Look at the identity's payments and adjustments before concluding anything. A wallet app shows a negative balance as 0.

**Security**

- With sending authorized, a compromised part of this service could have sent payments past the caps. The process that the internet and wallet apps reach no longer holds any credential that can pay.

**Features**

- Release Payment action, for a payment your node will never finish. The System page lists the payments in flight.
- Authorize Sending is now named Configure Sending. It has two optional limits (payments in flight at once, and how long an app waits for a payment) and opens on the caps in force. Its Sending enabled switch now opens off unless sending is already on.
- An identity's page shows what was received for a settled invoice when it differs from the invoice's amount, and lists any invoice settled for less.

**Changes**

- A payment in flight counts against the 24-hour cap until your node says how it ended. The 15-minute rule is gone.
- A payment your node turns down before it starts (one to your own node, for example) is reported as refused after about a minute, not at once.

**Fixes**

- With about 40 channels or more, the dashboard said the guard was not answering.
- On StartOS 0.4.3, startos.internal was listed as a public domain.
- An identity whose adjustments include very large credits and debits could be shown a wrong balance.`,
    es_ES: `Versión de mantenimiento sin cambios visibles para el usuario desde 0.2.0:0. A continuación figuran las notas de 0.2.0:0, para quien actualice desde una versión anterior.

Los pagos los realiza ahora el propio guardián, lo que cierra un problema de seguridad comunicado en privado por dritzps. Se recomienda actualizar si los envíos están autorizados. Sus límites y ajustes se conservan.

**Antes y después de actualizar**

- Actualice cuando no haya ningún pago pendiente.
- Si había uno pendiente, puede seguir pendiente después. La interfaz de administración lo indica entonces en el panel y lo muestra en la página Sistema con su hash de pago. Ejecute la acción Liberar pago con ese hash para resolverlo.
- No vuelva a una versión anterior mientras haya un pago en curso: las versiones anteriores no lo conocen.
- Tras volver a una versión anterior, los envíos quedan desactivados hasta que ejecute de nuevo Autorizar envíos. El formulario de esa versión se abre con sus valores por defecto, así que vuelva a introducir sus límites.
- Las notas de 0.1.6:0 decían que un saldo por debajo de cero significa que una identidad envió más de lo que tenía; sin embargo, un saldo así también puede deberse a un débito manual. Revise los pagos y los ajustes de la identidad antes de sacar conclusiones. Una aplicación de monedero muestra un saldo negativo como 0.

**Seguridad**

- Con los envíos autorizados, una parte comprometida de este servicio podía enviar pagos por encima de los límites. El proceso al que acceden internet y las aplicaciones de monedero ya no tiene ninguna credencial que pueda pagar.

**Novedades**

- Acción Liberar pago, para un pago que su nodo nunca terminará. La página Sistema muestra los pagos en curso.
- Autorizar envíos se llama ahora Configurar envíos. Tiene dos límites opcionales (pagos en curso a la vez y cuánto espera una aplicación un pago) y se abre con los límites vigentes. Su interruptor Envíos habilitados se abre ahora desactivado salvo que los envíos ya estén activados.
- La página de una identidad muestra lo recibido por una factura pagada cuando difiere de su importe, y enumera las facturas dadas por pagadas por menos de su importe.

**Cambios**

- Un pago en curso cuenta para el límite de 24 horas hasta que su nodo indique cómo terminó. Desaparece la regla de los 15 minutos.
- Un pago que su nodo rechaza antes de iniciarlo (por ejemplo, uno a su propio nodo) se comunica como rechazado al cabo de un minuto aproximadamente, no al instante.

**Correcciones**

- Con unos 40 canales o más, el panel indicaba que el guardián no respondía.
- En StartOS 0.4.3, startos.internal aparecía como dominio público.
- Una identidad cuyos ajustes incluyen créditos y débitos muy grandes podía mostrar un saldo incorrecto.`,
    de_DE: `Wartungsversion ohne für Nutzer sichtbare Änderungen seit 0.2.0:0. Es folgen die Hinweise zu 0.2.0:0 für alle, die von einer früheren Version aktualisieren.

Zahlungen führt jetzt der Guard selbst aus. Das schließt ein von dritzps vertraulich gemeldetes Sicherheitsproblem. Ein Update wird empfohlen, wenn das Senden autorisiert ist. Ihre Limits und Einstellungen bleiben erhalten.

**Vor und nach dem Update**

- Aktualisieren Sie, wenn keine Zahlung aussteht.
- Stand eine Zahlung aus, kann sie danach ausstehend bleiben. Die Admin-Oberfläche nennt sie dann im Dashboard und führt sie auf der Seite „System“ mit ihrem Zahlungs-Hash auf. Führen Sie die Aktion „Zahlung freigeben“ mit diesem Hash aus, um sie zu klären.
- Kehren Sie nicht zu einer früheren Version zurück, solange eine Zahlung läuft: Frühere Versionen kennen sie nicht.
- Nach der Rückkehr zu einer früheren Version bleibt das Senden aus, bis Sie „Senden autorisieren“ erneut ausführen. Das Formular jener Version öffnet sich mit seinen eigenen Standardwerten; geben Sie Ihre Limits also erneut ein.
- In den Hinweisen zu 0.1.6:0 hieß es, ein Guthaben unter null bedeute, dass eine Identität mehr gesendet hat, als sie besaß; ein solches Guthaben kann jedoch auch durch eine manuelle Belastung entstehen. Sehen Sie sich die Zahlungen und Anpassungen der Identität an, bevor Sie Schlüsse ziehen. Eine Wallet-App zeigt ein negatives Guthaben als 0 an.

**Sicherheit**

- Bei autorisiertem Senden hätte ein kompromittierter Teil dieses Dienstes Zahlungen über die Limits hinaus senden können. Der Prozess, den das Internet und Wallet-Apps erreichen, besitzt keine Zugangsdaten mehr, mit denen gezahlt werden kann.

**Neu**

- Aktion „Zahlung freigeben“ für eine Zahlung, die Ihr Node nie abschließen wird. Die Seite „System“ zeigt die laufenden Zahlungen.
- „Senden autorisieren“ heißt jetzt „Senden konfigurieren“. Die Aktion hat zwei optionale Grenzen (gleichzeitig laufende Zahlungen und wie lange eine App auf eine Zahlung wartet) und öffnet sich mit den geltenden Limits. Der Schalter „Senden aktiviert“ ist beim Öffnen jetzt aus, sofern das Senden nicht bereits eingeschaltet ist.
- Die Seite einer Identität zeigt bei einer beglichenen Rechnung den erhaltenen Betrag, wenn er vom Rechnungsbetrag abweicht, und listet Rechnungen auf, die für weniger als ihren Betrag beglichen wurden.

**Änderungen**

- Eine laufende Zahlung zählt zum 24-Stunden-Limit, bis Ihr Node meldet, wie sie ausgegangen ist. Die 15-Minuten-Regel entfällt.
- Eine Zahlung, die Ihr Node ablehnt, bevor er sie beginnt (etwa eine an den eigenen Node), wird nach etwa einer Minute als abgelehnt gemeldet, nicht sofort.

**Korrekturen**

- Bei etwa 40 oder mehr Kanälen meldete das Dashboard, der Guard antworte nicht.
- Unter StartOS 0.4.3 wurde startos.internal als öffentliche Domain aufgeführt.
- Bei einer Identität mit sehr großen Gutschriften und Belastungen unter ihren Anpassungen konnte ein falsches Guthaben angezeigt werden.`,
    pl_PL: `Wydanie konserwacyjne bez zmian widocznych dla użytkownika od wersji 0.2.0:0. Poniżej znajdują się informacje o wersji 0.2.0:0 dla osób aktualizujących z wcześniejszej wersji.

Płatności wykonuje teraz sam strażnik, co usuwa problem z bezpieczeństwem zgłoszony poufnie przez dritzps. Aktualizacja jest zalecana, jeśli wysyłanie jest autoryzowane. Limity i ustawienia zostają zachowane.

**Przed aktualizacją i po niej**

- Aktualizuj, gdy żadna płatność nie oczekuje.
- Jeśli jakaś oczekiwała, może pozostać oczekująca. Panel administracyjny wskazuje ją wtedy na pulpicie i pokazuje na stronie „System” wraz z jej hashem płatności. Uruchom akcję „Zwolnij płatność” z tym hashem, aby ją rozstrzygnąć.
- Nie wracaj do wcześniejszej wersji, gdy płatność jest w toku: wcześniejsze wersje o niej nie wiedzą.
- Po powrocie do wcześniejszej wersji wysyłanie pozostaje wyłączone, dopóki ponownie nie uruchomisz akcji „Autoryzuj wysyłanie”. Formularz tamtej wersji otwiera się z własnymi wartościami domyślnymi, więc wpisz swoje limity ponownie.
- Uwagi do wersji 0.1.6:0 podawały, że saldo poniżej zera oznacza, iż tożsamość wysłała więcej, niż miała; takie saldo może jednak wynikać również z ręcznego obciążenia. Zanim wyciągniesz wnioski, sprawdź płatności i korekty tożsamości. Aplikacja portfela pokazuje ujemne saldo jako 0.

**Bezpieczeństwo**

- Przy autoryzowanym wysyłaniu przejęta część tej usługi mogła wysyłać płatności ponad limity. Proces, do którego mają dostęp internet i aplikacje portfela, nie ma już żadnego poświadczenia, którym można płacić.

**Nowości**

- Akcja „Zwolnij płatność” dla płatności, której węzeł nigdy nie zakończy. Strona „System” pokazuje płatności w toku.
- Akcja „Autoryzuj wysyłanie” nazywa się teraz „Konfiguruj wysyłanie”. Ma dwa opcjonalne ograniczenia (liczba płatności w toku jednocześnie oraz czas oczekiwania aplikacji na płatność) i otwiera się z obowiązującymi limitami. Przełącznik „Wysyłanie włączone” jest teraz po otwarciu wyłączony, chyba że wysyłanie jest już włączone.
- Strona tożsamości pokazuje kwotę otrzymaną za opłaconą fakturę, gdy różni się ona od kwoty faktury, oraz wymienia faktury rozliczone na kwotę mniejszą niż ich własna.

**Zmiany**

- Płatność w toku wlicza się do limitu dobowego, dopóki węzeł nie poda, jak się zakończyła. Reguła 15 minut została usunięta.
- Płatność, którą węzeł odrzuca przed jej rozpoczęciem (na przykład do własnego węzła), jest zgłaszana jako odrzucona po około minucie, a nie od razu.

**Poprawki**

- Przy około 40 lub więcej kanałach pulpit pokazywał, że strażnik nie odpowiada.
- W StartOS 0.4.3 startos.internal było wymieniane jako domena publiczna.
- Tożsamość, której korekty obejmują bardzo duże uznania i obciążenia, mogła mieć pokazane błędne saldo.`,
    fr_FR: `Version de maintenance sans changement visible pour l'utilisateur depuis 0.2.0:0. Les notes de la version 0.2.0:0 suivent, pour qui met à jour depuis une version antérieure.

Les paiements sont désormais effectués par le gardien lui-même, ce qui corrige un problème de sécurité signalé en privé par dritzps. La mise à jour est recommandée si les envois sont autorisés. Vos plafonds et réglages sont conservés.

**Avant et après la mise à jour**

- Mettez à jour lorsqu'aucun paiement n'est en attente.
- Si un paiement était en attente, il peut le rester ensuite. L'interface d'administration le signale alors sur le tableau de bord et l'affiche sur la page Système avec son hash de paiement. Lancez l'action Libérer un paiement avec ce hash pour le régler.
- Ne revenez pas à une version antérieure tant qu'un paiement est en cours : les versions antérieures n'en ont pas connaissance.
- Après un retour à une version antérieure, l'envoi reste désactivé jusqu'à ce que vous relanciez Autoriser les envois. Le formulaire de cette version s'ouvre sur ses propres valeurs par défaut : saisissez de nouveau vos plafonds.
- Les notes de la version 0.1.6:0 indiquaient qu'un solde inférieur à zéro signifie qu'une identité a envoyé plus qu'elle ne détenait ; un tel solde peut toutefois aussi résulter d'un débit manuel. Consultez les paiements et les ajustements de l'identité avant de conclure. Une application de portefeuille affiche un solde négatif comme 0.

**Sécurité**

- Avec les envois autorisés, une partie compromise de ce service aurait pu envoyer des paiements au-delà des plafonds. Le processus accessible depuis Internet et les applications de portefeuille ne détient plus aucun identifiant permettant de payer.

**Nouveautés**

- Action Libérer un paiement, pour un paiement que votre nœud ne terminera jamais. La page Système liste les paiements en cours.
- Autoriser les envois s'appelle désormais Configurer les envois. L'action propose deux limites facultatives (paiements en cours simultanés et durée d'attente d'un paiement par une application) et s'ouvre sur les plafonds en vigueur. Son interrupteur Envois activés s'ouvre désormais désactivé, sauf si l'envoi est déjà activé.
- La page d'une identité affiche le montant reçu pour une facture réglée lorsqu'il diffère du montant de la facture, et liste les factures réglées pour moins que leur montant.

**Changements**

- Un paiement en cours compte dans le plafond de 24 heures jusqu'à ce que votre nœud indique comment il s'est terminé. La règle des 15 minutes disparaît.
- Un paiement que votre nœud refuse avant de le commencer (vers votre propre nœud, par exemple) est signalé comme refusé au bout d'une minute environ, et non immédiatement.

**Corrections**

- Avec environ 40 canaux ou plus, le tableau de bord indiquait que le gardien ne répondait pas.
- Sous StartOS 0.4.3, startos.internal figurait parmi les domaines publics.
- Une identité dont les ajustements comportent des crédits et des débits très importants pouvait afficher un solde erroné.`,
  },
  // Data is compatible back to 0.1.1:0, the multi-domain format.
  migrations: {
    up: async () => {},
    down: async () => {},
  },
})
