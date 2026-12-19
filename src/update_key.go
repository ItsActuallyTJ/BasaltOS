package main

// updatePublicKey checks every update a box installs over the network. The
// private half is BASALT_UPDATE_KEY, a secret of the GitHub repository; the
// release workflow signs with it. Changing this key means boxes on older
// versions refuse new updates until they are reinstalled from an ISO.
const updatePublicKey = `-----BEGIN PUBLIC KEY-----
MCowBQYDK2VwAyEApXtA6Tg7z7W6HiKrg+YtzEpST56AN4VoLp6KYZltY8M=
-----END PUBLIC KEY-----
`
