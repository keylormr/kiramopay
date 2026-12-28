# Cuenta de revisión para Google Play y App Store

La cuenta con la que el equipo de cada tienda entra a revisar KiramoPay. Queda
encendida mientras la app esté publicada: las dos tiendas la usan en cada
actualización, no solo en la primera.

Qué piden: Google, credenciales reutilizables, válidas desde cualquier lugar, en
inglés y sin código de un solo uso
([requisitos](https://support.google.com/googleplay/android-developer/answer/15748846));
Apple, una cuenta activa con usuario y contraseña y el servidor encendido
([directrices](https://developer.apple.com/app-store/review/guidelines/)).

## Encenderla

En Render, servicio de la API, sección Environment:

| Variable | Valor |
|---|---|
| `REVIEW_ACCOUNT_USERNAME` | De 3 a 20 caracteres, empieza por letra, sin espacios, y no empieza por `kiramo` |
| `REVIEW_ACCOUNT_PASSWORD` | Al menos 8 caracteres, con mayúscula, minúscula, número y símbolo. Que no se use en ningún otro lado |

Después, **Save and deploy**. La cuenta se crea sola al arrancar. Si un valor no
sirve o falta uno de los dos, queda apagada y el registro del servicio dice por qué
(buscar `cuenta de revision`).

El usuario no debe ser adivinable, y ninguno de los dos valores se escribe en este
repositorio, que es público: cinco contraseñas equivocadas pausan la entrada quince
minutos, y con el usuario a la vista cualquiera podría hacerlo en plena revisión.

**Comprobarla antes de enviar la app:** entrar con esos dos valores desde un teléfono
donde nunca se haya usado. Tiene que verse el inicio con 80 000 CRC y 100 USD, sin
pedir ningún código. Mirar también en SINPE que el teléfono de `Test Contact` sea
8000-0092: si alguien se registró antes con ese número, la cuenta usa otro y hay que
cambiarlo en los dos textos de abajo.

## Apagarla

Borrar `REVIEW_ACCOUNT_PASSWORD` (o las dos) en Render y volver a desplegar. La cuenta
queda bloqueada, sus sesiones se cierran, y ni ella ni `Test Contact` ni `Test Store`
pueden recibir o enviar dinero. Volver a poner los valores y desplegar la deja como
estaba, aunque se haya apagado con una eliminación de cuenta a medias.

Para cambiar la contraseña se cambia el valor y se despliega: la anterior deja de servir.
Si se cambia, hay que actualizarla también en las dos tiendas.

**Antes de volver a una versión de la API anterior a esta cuenta**, apagarla, desplegar y
comprobar dos cosas: que ya no entra, y que el registro del servidor dice
`cuenta de revision de las tiendas apagada`. Solo después, volver atrás. Con la cuenta
encendida, lo que encierra el dinero de prueba es el programa, y una versión anterior la
dejaría entrar con su contraseña y mover ese dinero hacia cuentas de verdad. Apagada, las
tres quedan cerradas en el libro contable, y eso las versiones anteriores sí lo respetan.

## Qué es y qué no puede hacer

- Entra siempre con contraseña, como cualquier persona. No es una cuenta de
  demostración y no usa `DEMO_LOGIN_ENABLED`.
- Tiene 80 000 CRC y 100 USD de prueba. Todo el dinero de prueba junto es menos de lo
  que pide el segundo factor en una sola operación (100 000 CRC o 200 USD), así que
  nunca aparece un código que quien revisa no pueda recibir. Ninguna otra cuenta tiene
  menos protección por eso.
- Ese dinero solo se mueve entre ella, `Test Contact` y `Test Store`, en los dos
  sentidos. Lo decide el libro contable en cada asiento, no cada pantalla. Hacia
  cualquier otra cuenta, comercio o servicio, el servidor responde
  `REVIEW_ACCOUNT_LIMITED`; para las demás personas, su teléfono es un número sin
  cuenta, y ella tampoco encuentra a nadie por su teléfono. Un código QR sí muestra a
  quién se le paga, igual que a cualquiera que lo escanee; pagarlo es lo que se rechaza.
- No cambia su contraseña ni su perfil: la usan varias personas y la siguiente no
  podría entrar.
- Ve lo mismo que cualquiera, también lo que está en pausa: comprar cripto, los
  recibos y las recargas sin convenio.
- Se restaura sola cuando pasa una hora sin que nadie entre: saldo, metas de ahorro,
  acuerdos, segundo factor e idioma. Si alguien probó la eliminación de la cuenta,
  también vuelve.

El dinero de prueba está en el libro con su propia cuenta de emisión
(`SYSTEM:REVIEW:CRC` y `SYSTEM:REVIEW:USD`). No toca la reserva ni el capital propio, y
la prueba de reservas que se publica no lo cuenta.

## Texto para Google Play

Play Console: **Monitor and improve > Policy and programs > App content**, apartado
**Sign-in details**, botón para agregar instrucciones. El usuario y la contraseña van
en sus campos; esto, en **Any other instructions**:

```text
No one-time code or two-step verification is needed. The account works from any location and does not expire.

On the sign-in screen, type the username in "Username, ID, email or phone", then the password. If the app offers fingerprint sign-in, tap "Not now".

The account holds test money (80,000 CRC and 100 USD). It can only be sent to our test contact and test store:
- Send money: SINPE tab, phone 8000-0092 (Test Contact).
- Pay with QR: Home, Scan, "Choose an image", with https://kiramopay.com/review/test-store-crc.png

Buying crypto, bill payments and top-ups are not available yet; the app says so. The account resets after one hour without use.
```

## Texto para App Store

App Store Connect, la versión de la app, **App Review Information**: marcar que hace
falta iniciar sesión, usuario y contraseña en sus campos, y esto en **Notes** (el
límite es de 4000 bytes):

```text
KiramoPay is a digital wallet for Costa Rica.

SIGNING IN
Use the username and password provided above. No one-time code or two-step verification is needed, and the account works from any location. On the sign-in screen, type the username in "Username, ID, email or phone", then the password. If the app offers biometric sign-in, tap "Not now".

TEST MONEY
The account holds 80,000 CRC (Costa Rican colones) and 100 USD of test money with no real value. It can only move between this account, our test contact and our test store. It cannot be sent anywhere else. Depending on the screen, you will see that the phone number has no KiramoPay account (this is what the SINPE tab shows) or a message saying this is a review account.

WHAT YOU CAN TRY
1. Send money: SINPE tab, phone 8000-0092 (Test Contact), any amount up to the balance.
2. Pay a store with QR: Home, Scan. Read the code from another screen, or save it and use "Choose an image":
   Colones: https://kiramopay.com/review/test-store-crc.png
   US dollars: https://kiramopay.com/review/test-store-usd.png
   You can also use "Or enter the code manually" with this text:
   KP:merchant_dynamic:7e570001:0:CRC:i7e57c0de0000000000000001
3. Split a bill: Home, Split. For the participant, enter both the name (Test Contact) and the phone (8000-0092).
4. Protected payment (escrow): Profile, Protected payments, New agreement, seller phone 8000-0092. Then tap Fund and Release to seller.
5. Savings goals: Home, Goals.

DELETING THE ACCOUNT
Profile, Security, Delete my account. As with any wallet, nothing can be pending and the balance must be zero first: in Protected payments, tap Release to seller or Cancel agreement on any open agreement; then withdraw any goal, send all the colones to 8000-0092 and pay all the dollars to the US dollar code above. You can then complete the request: type the confirmation word and the password, enter an email address for the written reply, and accept the 30-day term.

GOOD TO KNOW
- Buying crypto, bill payments and mobile top-ups are not available yet, and the app says so on those screens.
- The password and the profile of this account cannot be changed, because the review team shares it.
- After one hour without use the account resets by itself, including after a deletion request: balance, goals and language go back to the start.

Questions: soporte@kiramopay.com
```

Las dos imágenes están en `public/review/`. Un código escaneado por una persona de
verdad no cobra nada: el comercio de prueba no recibe pagos de otras cuentas.
