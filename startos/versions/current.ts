import { VersionInfo } from '@start9labs/start-sdk'

export const current = VersionInfo.of({
  version: '0.1.6:0',
  releaseNotes: {
    en_US: `Fixes a security issue reported privately by dritzps. Updating is recommended if sending is authorized and any app is connected with permission to pay.

**After updating**

- Look at each identity's balance in the Admin UI. A balance below zero means the identity sent more than it held.

**Security**

- With a payment request of a certain size, a connected app could send a payment that its identity had no balance for and that its connection's limits should have refused. The node's per-payment and 24-hour caps still applied.`,
    es_ES: `Corrige un problema de seguridad comunicado en privado por dritzps. Se recomienda actualizar si los envíos están autorizados y hay alguna aplicación conectada con permiso para pagar.

**Después de actualizar**

- Revise el saldo de cada identidad en la interfaz de administración. Un saldo por debajo de cero significa que la identidad envió más de lo que tenía.

**Seguridad**

- Con una solicitud de pago de cierto tamaño, una aplicación conectada podía enviar un pago para el que su identidad no tenía saldo y que los límites de su conexión deberían haber rechazado. Los límites del nodo por pago y de 24 horas seguían aplicándose.`,
    de_DE: `Behebt ein von dritzps vertraulich gemeldetes Sicherheitsproblem. Ein Update wird empfohlen, wenn das Senden autorisiert ist und eine App mit Zahlungsberechtigung verbunden ist.

**Nach dem Update**

- Prüfen Sie in der Admin-Oberfläche das Guthaben jeder Identität. Ein Guthaben unter null bedeutet, dass die Identität mehr gesendet hat, als sie besaß.

**Sicherheit**

- Mit einer Zahlungsanfrage bestimmter Größe konnte eine verbundene App eine Zahlung senden, für die ihre Identität kein Guthaben hatte und die die Limits ihrer Verbindung hätten ablehnen müssen. Die Limits des Nodes pro Zahlung und für 24 Stunden galten weiterhin.`,
    pl_PL: `Naprawia problem z bezpieczeństwem zgłoszony poufnie przez dritzps. Aktualizacja jest zalecana, jeśli wysyłanie jest autoryzowane i połączona jest jakakolwiek aplikacja z uprawnieniem do płacenia.

**Po aktualizacji**

- Sprawdź w panelu administracyjnym saldo każdej tożsamości. Saldo poniżej zera oznacza, że tożsamość wysłała więcej, niż miała.

**Bezpieczeństwo**

- Za pomocą żądania płatności o określonej wielkości połączona aplikacja mogła wysłać płatność, na którą jej tożsamość nie miała środków i którą limity jej połączenia powinny były odrzucić. Limity węzła na płatność i dobowy nadal obowiązywały.`,
    fr_FR: `Corrige un problème de sécurité signalé en privé par dritzps. La mise à jour est recommandée si les envois sont autorisés et qu'une application est connectée avec l'autorisation de payer.

**Après la mise à jour**

- Vérifiez le solde de chaque identité dans l'interface d'administration. Un solde inférieur à zéro signifie que l'identité a envoyé plus qu'elle ne possédait.

**Sécurité**

- Avec une demande de paiement d'une certaine taille, une application connectée pouvait envoyer un paiement pour lequel son identité n'avait pas de solde et que les limites de sa connexion auraient dû refuser. Les plafonds du nœud par paiement et sur 24 heures continuaient de s'appliquer.`,
  },
  // Data is compatible back to 0.1.1:0, the multi-domain format.
  migrations: {
    up: async () => {},
    down: async () => {},
  },
})
