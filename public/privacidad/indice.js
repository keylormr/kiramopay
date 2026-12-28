// El indice de la politica. La pagina se lee entera sin este archivo: aqui solo
// se cierra el indice en el telefono (queda pegado arriba) y se marca la seccion
// que se esta leyendo.
(function () {
  'use strict';

  var raiz = document.documentElement;
  var detalle = document.getElementById('indice');
  if (!detalle || !window.matchMedia) return;

  var ancha = window.matchMedia('(min-width: 64rem)');
  raiz.className += ' con-js';

  // En pantalla ancha el indice va siempre abierto, en su columna.
  function acomodar() { detalle.open = ancha.matches; }
  acomodar();
  if (ancha.addEventListener) ancha.addEventListener('change', acomodar);

  detalle.addEventListener('click', function (e) {
    var enlace = e.target.closest ? e.target.closest('a') : null;
    if (enlace && !ancha.matches) detalle.open = false;
  });

  document.addEventListener('keydown', function (e) {
    if (e.key !== 'Escape' || ancha.matches || !detalle.open) return;
    detalle.open = false;
    detalle.querySelector('summary').focus();
  });

  document.addEventListener('click', function (e) {
    if (!ancha.matches && detalle.open && !detalle.contains(e.target)) detalle.open = false;
  });

  document.addEventListener('DOMContentLoaded', function () {
    var enlaces = [].slice.call(detalle.querySelectorAll('a'));
    var titulos = enlaces.map(function (a) { return document.getElementById(a.hash.slice(1)); });
    var pendiente = false;

    // La seccion actual es la ultima cuyo titulo ya paso el primer tercio.
    function marcar() {
      pendiente = false;
      var actual = -1;
      var linea = window.innerHeight / 3;
      titulos.forEach(function (h, i) { if (h && h.getBoundingClientRect().top <= linea) actual = i; });
      var alFinal = window.innerHeight + window.pageYOffset >= raiz.scrollHeight - 4;
      if (alFinal && window.pageYOffset > 0) actual = titulos.length - 1;
      enlaces.forEach(function (a, i) {
        if (i === actual) a.setAttribute('aria-current', 'true');
        else a.removeAttribute('aria-current');
      });
    }

    window.addEventListener('scroll', function () {
      if (pendiente) return;
      pendiente = true;
      window.requestAnimationFrame(marcar);
    }, { passive: true });
    marcar();
  });
})();
