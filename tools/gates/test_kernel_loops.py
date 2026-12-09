import sys
import unittest
from pathlib import Path

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
import gates  # noqa: E402

KERNEL = (HERE.parent.parent / gates.KERNEL).read_text()
# A synthetic kernel with each rule's passing shape: the pinned forms, one row step, a data loop, a fixed loop, a sort.
FORMS = ''.join(form + '\n' for form in gates.KERNEL_FORMS.values())
POLL = '    CHECK_FOR_INTERRUPTS();\n'
SCAN = '    r = systable_getnext(s);\n'
STEP = 'static HeapTuple row(SysScanDesc s, long *seen) {\n    HeapTuple r;\n' + POLL + SCAN + \
       '    if (HeapTupleIsValid(r)) (*seen)++;\n    return r;\n}\n'
DATA = 'static void walk(List *l) {\n    ListCell *lc;\n    each(lc, l) g(lfirst(lc));\n}\n'
FIXED = '#define MAXKEYS 8\nstatic void keys(int n) {\n    fixed_for(i, n, MAXKEYS) {\n        g(i);\n    }\n}\n'
SORT = 'static void order(void *a, size_t n) {\n    AZ_POLL();\n    qsort(a, n, 16, cmp);\n}\n'
BASE = FORMS + STEP + DATA + FIXED + SORT


def mutated(old, new, text=BASE):
    assert text.count(old) == 1, old
    return text.replace(old, new)


def faults(text, local=lambda name: False):
    return gates.kernel_loop_faults(text, 'kernel.c', local)


class KernelLoops(unittest.TestCase):
    def test_the_kernel_passes(self):
        self.assertEqual(faults(KERNEL), [])

    def test_the_synthetic_kernel_passes(self):
        self.assertEqual(faults(BASE), [])

    def test_a_bare_loop_fails_however_it_is_written(self):
        for name, text in (
                ('a data loop with its header on the next line', mutated('each(lc, l)', 'foreach\n(lc, l)')),
                ('a data-sized while annotated fixed', BASE + 'static int spin(int n) {\n    while (n--) g();   /* fixed */\n    return n;\n}\n'),
                ('a counted for', BASE + 'static void f(int n) {\n    for (int i = 0; i < MAXKEYS && i < n; i++) g();\n}\n'),
                ('a do loop', BASE + 'static void f(int n) {\n    do { n = g(); } while (n);\n}\n'),
                ('a list foreach', BASE + 'static void f(List *l) {\n    ListCell *lc;\n    foreach(lc, l) g();\n}\n'),
                ('a forboth', BASE + 'static void f(List *a, List *b) {\n    ListCell *x, *y;\n'
                              '    forboth(x, a, y, b) g();\n}\n')):
            with self.subTest(name):
                self.assertTrue(any('bare' in f for f in faults(text)), name)

    def test_the_forms_are_pinned(self):
        for name, text in (
                ('a form polling under if (0)', mutated('for (init; (AZ_POLL(), (cond)); step)',
                                                        'for (init; (({ if (0) AZ_POLL(); }), (cond)); step)')),
                ('a poll whose condition is false',
                 mutated('(INTERRUPTS_PENDING_CONDITION() ? ProcessInterrupts()',
                         '(false && INTERRUPTS_PENDING_CONDITION() ? ProcessInterrupts()')),
                ('a second definition', BASE + '#define each_while(cond) while (cond)\n'),
                ('an undef', BASE + '#undef each\n'),
                ('a macro hiding a loop', BASE + '#define SPIN(n) for (int i = 0; i < (n); i++)\n'),
                ('token pasting', BASE + '#define W(a, b) a##b\n')):
            with self.subTest(name):
                self.assertTrue(faults(text), name)

    def test_a_fixed_loop_has_a_constant_bound_and_keeps_its_counter(self):
        self.assertTrue(any('compile-time' in f for f in faults(mutated('fixed_for(i, n, MAXKEYS)', 'fixed_for(i, n, n)'))))
        body = 'static void f(int n) {\n    fixed_for(i, n, MAXKEYS) { if (g()) i = 0; }\n}\n'
        self.assertTrue(any('assigned' in f for f in faults(BASE + body)))
        reread = 'static void f(int n) {\n    fixed_for(i, n, MAXKEYS) h(&i);\n}\n'
        self.assertTrue(any('assigned' in f for f in faults(BASE + reread)))

    def test_no_goto_back_no_unpolled_helper_no_second_file(self):
        self.assertTrue(faults(BASE + 'static void f(void) {\nagain:\n    if (g()) goto again;\n}\n'))
        self.assertEqual(faults(BASE + 'static void f(void) {\n    if (g()) goto out;\nout:\n    return;\n}\n'), [])
        self.assertTrue(faults(BASE + 'static List *f(List *a, List *b) { return list_concat_unique_ptr(a, b); }\n'))
        self.assertTrue(faults('#include "loops.h"\n' + BASE, local=lambda name: name == 'loops.h'))

    def test_a_sort_counts_as_a_data_loop_only_after_a_poll(self):
        self.assertTrue(any('qsort' in f for f in faults(mutated('    AZ_POLL();\n    qsort', '    qsort'))))
        self.assertTrue(any('qsort' in f for f in faults(mutated('    AZ_POLL();\n    qsort', '    AZ_POLL();\n    g();\n    qsort'))))
        self.assertEqual(faults(mutated('    AZ_POLL();\n    qsort', '    CHECK_FOR_INTERRUPTS();\n    qsort')), [])
        self.assertTrue(faults(BASE + 'static void f(void *a, size_t n) {\n    AZ_POLL();\n    list_union(a, n);\n}\n'))
        self.assertTrue(any('qsort' in f for f in faults(mutated('    AZ_POLL();\n    qsort', '    if (0) AZ_POLL();\n    qsort'))),
                        'a poll that is the body of a false condition')
        self.assertTrue(any('qsort' in f for f in faults(mutated('    AZ_POLL();\n    qsort', '    AZ_POLL();\nl:  qsort'))),
                        'a label between the poll and the sort')
        self.assertTrue(any('qsort' in f for f in faults(mutated('    AZ_POLL();\n    qsort',
                                                                 '    g();\n#if 0\n    AZ_POLL();\n#endif\n    qsort'))),
                        'a poll in a disabled preprocessor branch')

    def test_the_row_step_checks_for_a_cancel_before_its_scan(self):
        for name, text in (('the check removed', mutated(POLL, '')),
                           ('the check after the scan', mutated(POLL + SCAN, SCAN + POLL)),
                           ('the check under a false condition', mutated(POLL, '    if (0) CHECK_FOR_INTERRUPTS();\n')),
                           ('the check inside a nested block', mutated(POLL, '    { if (0) { CHECK_FOR_INTERRUPTS(); } }\n')),
                           ('a forward goto past the check onto the scan',
                            mutated(POLL + SCAN, '    if (g()) goto scan;\n' + POLL + 'scan:\n' + SCAN)),
                           ('a check in a disabled preprocessor branch',
                            mutated(POLL + SCAN, '    HeapTuple q;\n#if 0\n' + POLL + '#endif\n' + SCAN)),
                           ('a statement between the check and the scan', mutated(POLL + SCAN, POLL + '    g();\n' + SCAN)),
                           ('a second scan elsewhere', BASE + 'static HeapTuple again(SysScanDesc s) {\n' + POLL + '    return systable_getnext(s);\n}\n')):
            with self.subTest(name):
                self.assertTrue(any('row step' in f for f in faults(text)), name)
        renamed = mutated('static HeapTuple row(SysScanDesc s, long *seen)', 'static HeapTuple fetch_next(SysScanDesc s, long *seen)')
        self.assertEqual(faults(renamed), [], 'any function and parameter names')

    def test_loop_words_in_comments_and_literals_do_not_count(self):
        quoted = 'static const char *f(void) { return "for (;;) while (1)"; }   /* do { } */\n'
        self.assertEqual(faults(BASE + quoted), [])


if __name__ == '__main__':
    unittest.main()
